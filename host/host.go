// Package host provides throwaway Linux VMs for sandboxes: Fly Machines, VMs on
// AWS and Google Cloud, any machine over SSH, and Lima on a Mac.
package host

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/TrunchbullCI/sandspec/sandbox"
)

// VM is a machine a sandbox can run on.
type VM interface {
	sandbox.Host
	fmt.Stringer
}

// Provider creates and removes VMs. It only ever lists or removes the ones it
// created.
type Provider interface {
	// Name is "fly", "aws", "gcp", "lima" or "ssh".
	Name() string
	// Create returns a VM that removes itself after ttl, if the provider
	// owns the VM at all.
	Create(ctx context.Context, name string, ttl time.Duration, progress func(string)) (VM, error)
	// Find returns the VM created under a name.
	Find(ctx context.Context, name string) (VM, error)
	List(ctx context.Context) ([]Entry, error)
	Destroy(ctx context.Context, name string) error
}

// Cleaner is a provider that creates a VM for each sandbox.
type Cleaner interface {
	Provider
	// Clean removes what the VMs shared, once there are none left.
	Clean(ctx context.Context) error
}

// Fresh returns a provider that creates a new VM for each name, which no agent
// has used before. It fails for a host that is a single machine.
func Fresh(p Provider) (Cleaner, error) {
	switch p := p.(type) {
	case Cleaner:
		return p, nil
	case Lima:
		return limaCopies{p}, nil
	}
	return nil, fmt.Errorf("%s is a single machine, and every attempt needs a new VM; use fly, aws, gcp or lima", p.Name())
}

// Describe returns where a provider's VMs are and how big they are, or nothing
// where that is not known.
func Describe(p Provider) (region, size string) {
	switch p := p.(type) {
	case Fly:
		size = cmp.Or(p.Size, flySize)
		if p.Memory != 0 {
			size += fmt.Sprintf(", %d MiB", p.Memory)
		}
		return cmp.Or(p.Region, flyRegion), size
	case AWS:
		return p.Region, p.size()
	case GCP:
		return p.Zone, p.size()
	}
	return "", ""
}

// Entry is one VM in a list.
type Entry struct {
	Name     string
	Provider string
	ID       string
	State    string
	Expires  time.Time // zero when the VM does not expire
}

const (
	helperPackage = "github.com/TrunchbullCI/sandspec/cmd/simbox"
	remoteHelper  = "/usr/local/bin/simbox"
)

// helpers holds what this program has compiled. VMs are created in parallel,
// and none may copy a file that is being written.
var helpers = struct {
	sync.Mutex
	built map[string]string
}{built: map[string]string{}}

// shared is held while something is created that all VMs of a provider use.
var shared sync.Mutex

// helper returns the helper for a Linux architecture. SIMBOX_HELPER_<ARCH>
// names a ready one; otherwise it is compiled with the Go toolchain from the
// module that the calling program uses.
func helper(ctx context.Context, arch string) (string, error) {
	if p := os.Getenv("SIMBOX_HELPER_" + strings.ToUpper(arch)); p != "" {
		return p, nil
	}
	helpers.Lock()
	defer helpers.Unlock()
	if p := helpers.built[arch]; p != "" {
		return p, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	out := filepath.Join(cache, "simbox", "simbox-linux-"+arch)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", out, helperPackage)
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if text, err := cmd.CombinedOutput(); err != nil {
		err = fmt.Errorf("build the helper: %w\n%s", err, bytes.TrimSpace(text))
		if bytes.Contains(text, []byte("missing go.sum entry")) || bytes.Contains(text, []byte("no required module")) {
			err = fmt.Errorf("your module does not list the helper; run: go get -tool %s\n%w", helperPackage, err)
		}
		return "", err
	}
	helpers.built[arch] = out
	return out, nil
}

func fileHash(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// machine runs commands on a VM as root.
type machine struct {
	// shell returns the local command line that runs a script there.
	shell func(script string) []string
	// upload copies a local file there. When nil, it goes through shell.
	upload func(ctx context.Context, from, to string) error
	label  string
}

func (m *machine) String() string { return m.label }

func (m *machine) run(ctx context.Context, script string) (string, error) {
	argv := m.shell(script)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", m.label, err, bytes.TrimSpace(append(out, stderr.Bytes()...)))
	}
	return strings.TrimSpace(string(out)), nil
}

// install puts the helper on the VM, unless the same one is there.
func (m *machine) install(ctx context.Context, progress func(string)) error {
	out, err := m.run(ctx, "uname -sm; id -u; sha256sum "+remoteHelper+" 2>/dev/null || true")
	if err != nil {
		return err
	}
	f := strings.Fields(out)
	if len(f) < 3 || f[0] != "Linux" {
		return fmt.Errorf("%s is not a Linux machine: %q", m.label, out)
	}
	arch, ok := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[f[1]]
	if !ok {
		return fmt.Errorf("%s has an unsupported processor: %s", m.label, f[1])
	}
	if f[2] != "0" {
		return fmt.Errorf("%s: setup needs root there", m.label)
	}
	local, err := helper(ctx, arch)
	if err != nil {
		return err
	}
	want, err := fileHash(local)
	if err != nil {
		return err
	}
	if len(f) > 3 && f[3] == want {
		return nil
	}
	if progress != nil {
		progress("copying the helper to " + m.label)
	}
	packed, err := pack(local)
	if err != nil {
		return err
	}
	defer os.Remove(packed)
	tmp := "/tmp/simbox-" + want[:12]
	if m.upload != nil {
		err = m.upload(ctx, packed, tmp+".gz")
	} else {
		err = m.pipe(ctx, packed, tmp+".gz")
	}
	if err != nil {
		return err
	}
	_, err = m.run(ctx, fmt.Sprintf("gzip -dc %[1]s.gz > %[1]s && rm -f %[1]s.gz && echo '%[2]s  %[1]s' | sha256sum -c - >/dev/null && install -m 0755 %[1]s %[3]s && rm -f %[1]s", tmp, want, remoteHelper))
	return err
}

// pack compresses the helper, because some ways to a VM are slow.
func pack(name string) (string, error) {
	in, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.CreateTemp("", "simbox-*.gz")
	if err != nil {
		return "", err
	}
	z := gzip.NewWriter(out)
	_, err = io.Copy(z, in)
	return out.Name(), errors.Join(err, z.Close(), out.Close())
}

func (m *machine) pipe(ctx context.Context, from, to string) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	argv := m.shell("cat > " + to)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = f
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy to %s: %w: %s", m.label, err, bytes.TrimSpace(out))
	}
	return nil
}

// Connect starts "simbox connect" there and speaks to it over its standard
// input and output.
func (m *machine) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	argv := m.shell("exec " + remoteHelper + " connect")
	cmd := exec.Command(argv[0], argv[1:]...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c := &connection{Reader: out, WriteCloser: in, cmd: cmd, label: m.label}
	cmd.Stderr = &c.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { c.Close() })
	return c, nil
}

type connection struct {
	io.Reader
	io.WriteCloser
	cmd    *exec.Cmd
	stderr lockedBuffer
	label  string
	once   sync.Once
}

func (c *connection) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	if err != nil {
		if text := c.stderr.String(); text != "" {
			err = fmt.Errorf("%s: %w: %s", c.label, err, text)
		}
	}
	return n, err
}

func (c *connection) Close() error {
	c.once.Do(func() {
		c.WriteCloser.Close()
		done := make(chan struct{})
		go func() {
			_ = c.cmd.Wait() // the helper's daemon is what matters, not this
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = c.cmd.Process.Kill()
			<-done
		}
	})
	return nil
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b.Len() < 64<<10 {
		l.b.Write(p)
	}
	return len(p), nil
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.TrimSpace(l.b.String())
}

// quit stops the helper on a VM that outlives its sandbox.
func (m *machine) quit(ctx context.Context) error {
	_, err := m.run(ctx, "test ! -x "+remoteHelper+" || "+remoteHelper+" quit")
	return err
}

var errNone = errors.New("there is no sandbox with that name")
