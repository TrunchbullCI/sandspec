package box

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const (
	layerSpace = 8 << 30 // for all layers together, only used as needed
	keepLayers = 12
)

// built is a stack of layers, the newest first.
type built struct {
	base    string
	dirs    []string
	records map[string]string
	fresh   int
}

// build returns the layers of a plan, making those that do not exist yet.
func (d *daemon) build(ctx context.Context, p *wire.Plan, progress func(string)) (*built, error) {
	if err := os.MkdirAll(filepath.Join(stateDir, "live"), 0o700); err != nil {
		return nil, err
	}
	progress("base image " + p.Base)
	img, err := pull(ctx, imageCache, p.Base)
	if err != nil {
		return nil, fmt.Errorf("base image %q: %w", p.Base, err)
	}
	if err := checkBase(img, p); err != nil {
		return nil, err
	}
	layers := filepath.Join(stateDir, "layers")
	if err := mountLayers(layers); err != nil {
		return nil, fmt.Errorf("space for layers: %w", err)
	}
	b := &built{base: img.name, dirs: []string{img.dir}, records: map[string]string{}}
	key := img.name
	platform, err := names(filepath.Join(img.dir, "etc"))
	if err != nil {
		return nil, err
	}
	for i, st := range p.Stages {
		dir, records, err := findLayer(layers, key, st)
		if err != nil {
			return nil, err
		}
		if records == nil {
			progress("building " + st.Name)
			req := buildRequest{Lower: b.dirs, Work: dir, Steps: st.Steps}
			if i == len(p.Stages)-1 {
				req.Agents, req.Platform = p.Agents, platform
			}
			if records, err = d.buildLayer(ctx, req, dir, progress); err != nil {
				return nil, fmt.Errorf("%s: %w", st.Name, err)
			}
			b.fresh++
		}
		now := time.Now()
		_ = os.Chtimes(dir, now, now)
		b.dirs = append([]string{filepath.Join(dir, "diff")}, b.dirs...)
		maps.Copy(b.records, records)
		key = filepath.Base(dir)
		if i == 0 {
			more, err := names(filepath.Join(dir, "diff/etc"))
			if err != nil {
				return nil, err
			}
			platform = append(platform, more...)
		}
	}
	dropOldLayers(layers, b.dirs)
	return b, nil
}

func names(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var list []string
	for _, e := range entries {
		list = append(list, e.Name())
	}
	return list, nil
}

// checkBase refuses a base that the declaration cannot work on.
func checkBase(img *image, p *wire.Plan) error {
	data, err := os.ReadFile(filepath.Join(img.dir, "etc/os-release"))
	if err != nil {
		data, err = os.ReadFile(filepath.Join(img.dir, "usr/lib/os-release"))
	}
	if err != nil {
		return fmt.Errorf("the base image %s does not say what system it is: %w", p.Base, err)
	}
	release := map[string]string{}
	for line := range strings.Lines(string(data)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		release[k] = strings.Trim(v, `"'`)
	}
	oldest := map[string]string{"ubuntu": "24.04", "debian": "12"}
	id, version := release["ID"], release["VERSION_ID"]
	want, ok := oldest[id]
	if !ok {
		return fmt.Errorf("the base image %s is %s, and Apt and systemd need Debian or Ubuntu", p.Base, id)
	}
	if version != "" && (len(version) < len(want) || version < want) {
		return fmt.Errorf("the base image %s is %s %s; the oldest that works is %s", p.Base, id, version, want)
	}
	for _, n := range p.Needs {
		if len(n.Packages) == 0 && !slices.ContainsFunc(n.Paths, func(f string) bool {
			_, err := os.Lstat(filepath.Join(img.dir, f))
			return err == nil
		}) {
			return errors.New(n.Message)
		}
	}
	return nil
}

// mountLayers gives layers their own filesystem, because an overlay cannot
// write to another overlay, which is what some machines have as their root.
func mountLayers(dir string) error {
	mounts, err := readMounts("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	if slices.ContainsFunc(mounts, func(m mountInfo) bool { return m.path == dir }) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(dir + ".img"); err == nil && mountImage(dir+".img", dir) == nil {
		return nil
	}
	return makeFilesystem(dir+".img", dir, layerSpace)
}

func layerDir(layers string, parts ...any) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return filepath.Join(layers, hex.EncodeToString(sum[:12]))
}

// findLayer returns where a layer belongs, and its records if it is there.
func findLayer(layers, below string, st wire.Stage) (dir string, records map[string]string, err error) {
	free := layerDir(layers, below, st.Request)
	if records, err := readRecords(free); err == nil {
		same := true
		for k, v := range st.Locked {
			same = same && records[k] == v
		}
		if same {
			return free, records, nil
		}
	}
	if len(st.Locked) == 0 {
		return free, nil, nil
	}
	locked := layerDir(layers, below, st.Request, st.Locked)
	records, err = readRecords(locked)
	if err != nil {
		return locked, nil, nil
	}
	return locked, records, nil
}

func readRecords(dir string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "records.json"))
	if err != nil {
		return nil, err
	}
	records := map[string]string{}
	return records, json.Unmarshal(data, &records)
}

// dropOldLayers keeps the ones in use and the latest others.
func dropOldLayers(layers string, inUse []string) {
	type layer struct {
		dir  string
		used time.Time
	}
	var all []layer
	entries, _ := os.ReadDir(layers)
	for _, e := range entries {
		dir := filepath.Join(layers, e.Name())
		if info, err := e.Info(); err == nil && len(e.Name()) == 24 && !slices.Contains(inUse, filepath.Join(dir, "diff")) {
			all = append(all, layer{dir, info.ModTime()})
		}
	}
	slices.SortFunc(all, func(a, b layer) int { return b.used.Compare(a.used) })
	for _, l := range all[min(keepLayers, len(all)):] {
		os.RemoveAll(l.dir)
	}
}

type buildRequest struct {
	Lower []string
	Work  string
	Steps []wire.Step
	// Agents and Platform are set for the last layer, which is then checked
	// for anything an agent could use to become root.
	Agents   []string
	Platform []string
}

type buildEvent struct {
	Progress string            `json:",omitempty"`
	Error    string            `json:",omitempty"`
	Records  map[string]string `json:",omitempty"`
}

func (d *daemon) buildLayer(ctx context.Context, req buildRequest, final string, progress func(string)) (map[string]string, error) {
	tmp, err := os.MkdirTemp(filepath.Dir(final), "building-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o755); err != nil {
		return nil, err
	}
	req.Work = tmp
	input, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/proc/self/exe", "build")
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	diagnostics := &tail{}
	cmd.Stderr = diagnostics
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWIPC | unix.CLONE_NEWUTS,
		Pdeathsig:  unix.SIGKILL, Setsid: true,
	}
	if err := d.forker.do(cmd.Start); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { cmd.Process.Kill() })
	defer stop()
	dec := json.NewDecoder(out)
	var last buildEvent
	for {
		var e buildEvent
		if err := dec.Decode(&e); err != nil {
			break
		}
		if e.Progress != "" {
			progress("  " + e.Progress)
		}
		last = e
	}
	err = cmd.Wait()
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case last.Error != "":
		return nil, errors.New(last.Error)
	case err != nil || last.Records == nil:
		return nil, fmt.Errorf("the build stopped: %v: %s", err, diagnostics)
	}
	data, err := json.Marshal(last.Records)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(
		os.WriteFile(filepath.Join(tmp, "records.json"), data, 0o600),
		os.RemoveAll(filepath.Join(tmp, "work")), os.RemoveAll(final), os.Rename(tmp, final),
	); err != nil {
		return nil, err
	}
	return last.Records, nil
}

// Build runs the steps of one layer, as the first process of its own
// namespaces. It has the VM's network and is trusted, like whoever wrote the
// declaration.
func Build() {
	runtime.LockOSThread()
	enc := json.NewEncoder(os.Stdout)
	var req buildRequest
	err := json.NewDecoder(os.Stdin).Decode(&req)
	records := map[string]string{}
	if err == nil {
		err = req.run(records, func(text string) { _ = enc.Encode(buildEvent{Progress: text}) })
	}
	if err != nil {
		_ = enc.Encode(buildEvent{Error: err.Error()})
		os.Exit(1)
	}
	records["built"] = "yes"
	_ = enc.Encode(buildEvent{Records: records})
}

func (r *buildRequest) run(records map[string]string, progress func(string)) error {
	if err := (mount{"", "/", "", unix.MS_REC | unix.MS_PRIVATE, ""}).do(); err != nil {
		return err
	}
	root := filepath.Join(r.Work, "root")
	if err := mountOverlay(r.Lower, filepath.Join(r.Work, "diff"), filepath.Join(r.Work, "work"), root); err != nil {
		return err
	}
	resolv := filepath.Join(root, "etc/resolv.conf")
	_ = os.Remove(resolv)
	if err := os.WriteFile(resolv, nil, 0o644); err != nil {
		return err
	}
	if err := (mount{"/etc/resolv.conf", resolv, "", unix.MS_BIND, ""}).do(); err != nil {
		return err
	}
	if err := mountKernel(root); err != nil {
		return err
	}
	if err := (mount{"tmpfs", filepath.Join(root, "run"), "tmpfs", noExtras, "mode=0755"}).do(); err != nil {
		return err
	}
	if err := pivot(root); err != nil {
		return err
	}
	if err := unix.Sethostname([]byte("build")); err != nil {
		return err
	}
	unix.Umask(0o022)
	for _, st := range r.Steps {
		if st.File == nil {
			progress(st.Label)
		}
		var err error
		switch {
		case st.File != nil:
			err = putFile(st.File)
		case st.Package != nil:
			err = installPackage(st.Package, records)
		case st.Exec != nil:
			var out string
			if out, err = runStep(st); err == nil && st.Record != "" {
				records[st.Record] = strings.TrimRight(out, "\n")
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", st.Label, err)
		}
	}
	for _, name := range r.Agents {
		if err := audit(name, r.Platform); err != nil {
			return err
		}
	}
	return nil
}

func runStep(st wire.Step) (string, error) {
	e := st.Exec
	name := e.User
	if name == "" {
		name = "root"
	}
	who, err := lookUp(name)
	if err != nil {
		return "", err
	}
	cmd := exec.Command(e.Args[0], e.Args[1:]...)
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8", "SYSTEMD_OFFLINE=1",
		"HOME=" + who.home, "USER=" + name, "LOGNAME=" + name,
	}
	for _, k := range slices.Sorted(maps.Keys(e.Env)) {
		cmd.Env = append(cmd.Env, k+"="+e.Env[k])
	}
	cmd.Dir = e.Dir
	if cmd.Dir == "" {
		cmd.Dir = "/"
	}
	cmd.Stdin = bytes.NewReader(e.Input)
	if name != "root" {
		c := &syscall.Credential{Uid: uint32(who.uid), Gid: uint32(who.gid)}
		for _, g := range who.groups {
			c.Groups = append(c.Groups, uint32(g))
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: c}
	}
	var out bytes.Buffer
	diagnostics := &tail{}
	cmd.Stdout = io.MultiWriter(&out, diagnostics)
	cmd.Stderr = diagnostics
	if st.Record == "" {
		cmd.Stdout = diagnostics
	}
	if err := cmd.Run(); err != nil {
		text := diagnostics.String()
		if strings.Contains(text, "E: Version ") && strings.Contains(text, "was not found") {
			text += "\nA pinned or locked version is gone from the archive. Pin another one, or delete the lock file to resolve versions again."
		}
		return "", fmt.Errorf("%w\n%s", err, lastLines(text, 25))
	}
	return out.String(), nil
}

func lastLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// putFile makes a file, directory or link look exactly as declared.
func putFile(f *wire.File) error {
	uid, gid, err := owner(f.Owner, f.Group)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(path.Dir(f.Path), 0o755); err != nil {
		return err
	}
	old, err := os.Lstat(f.Path)
	if err == nil && !(f.Dir && old.IsDir()) {
		if old.IsDir() {
			return errors.New("a directory is in the way")
		}
		if err := os.Remove(f.Path); err != nil {
			return err
		}
	}
	switch {
	case f.Link != "":
		return os.Symlink(f.Link, f.Path)
	case f.Dir:
		err = os.MkdirAll(f.Path, 0o755)
	default:
		err = os.WriteFile(f.Path, f.Data, 0o600)
	}
	// chown clears the setuid and setgid bits, so the mode comes last.
	return errors.Join(err, os.Lchown(f.Path, uid, gid), unix.Chmod(f.Path, f.Mode))
}

const npmRegistry = "https://registry.npmjs.org/"

// installPackage unpacks a program after checking it against the published
// hash, and against the lock's if there is one.
func installPackage(p *wire.Package, records map[string]string) error {
	client := &http.Client{Timeout: 10 * time.Minute}
	get := func(url string) (*http.Response, error) {
		r, err := client.Get(url)
		if err == nil && r.StatusCode != http.StatusOK {
			r.Body.Close()
			err = fmt.Errorf("%s: %s", url, r.Status)
		}
		return r, err
	}
	address, integrity, err := published(p, get)
	if err != nil {
		return err
	}
	if p.Integrity != "" && p.Integrity != integrity {
		return fmt.Errorf("it is published with %s, the lock file has %s", integrity, p.Integrity)
	}
	var sum hash.Hash
	kind, _, _ := strings.Cut(integrity, "-")
	switch kind {
	case "sha512":
		sum = sha512.New()
	case "sha256":
		sum = sha256.New()
	default:
		return fmt.Errorf("it is published without a usable hash: %q", integrity)
	}
	r, err := get(address)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	f, err := os.CreateTemp("/run", "package-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := io.Copy(io.MultiWriter(f, sum), r.Body); err != nil {
		return err
	}
	if got := kind + "-" + base64.StdEncoding.EncodeToString(sum.Sum(nil)); got != integrity {
		return fmt.Errorf("the download has %s, want %s", got, integrity)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := unpackPackage(f, p); err != nil {
		return err
	}
	records[p.Record] = integrity
	return nil
}

// published returns where a package is and its hash as npm writes it, such as
// "sha512-" and base64.
func published(p *wire.Package, get func(string) (*http.Response, error)) (address, integrity string, err error) {
	from := p.Sums
	if p.URL == "" {
		from = npmRegistry + p.Name + "/" + p.Version
	}
	r, err := get(from)
	if err != nil {
		return "", "", err
	}
	defer r.Body.Close()
	body := io.LimitReader(r.Body, 16<<20)
	if p.URL == "" {
		var meta struct {
			Dist struct{ Tarball, Integrity string }
		}
		err := json.NewDecoder(body).Decode(&meta)
		return meta.Dist.Tarball, meta.Dist.Integrity, err
	}
	list, err := io.ReadAll(body)
	if err != nil {
		return "", "", err
	}
	for line := range strings.Lines(string(list)) {
		f := strings.Fields(line)
		if len(f) != 2 || strings.TrimPrefix(f[1], "*") != path.Base(p.URL) {
			continue
		}
		sum, err := hex.DecodeString(f[0])
		if err != nil || len(sum) != sha256.Size {
			return "", "", fmt.Errorf("%s has no sha256 for %s: %q", p.Sums, path.Base(p.URL), f[0])
		}
		return p.URL, "sha256-" + base64.StdEncoding.EncodeToString(sum), nil
	}
	return "", "", fmt.Errorf("%s does not list %s", p.Sums, path.Base(p.URL))
}

func unpackPackage(r io.Reader, p *wire.Package) error {
	if err := os.MkdirAll(p.Into, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(p.Into)
	if err != nil {
		return err
	}
	defer root.Close()
	z, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(z)
	files := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(h.Name, p.Strip)
		if !ok || h.Typeflag != tar.TypeReg || name == "" {
			continue
		}
		if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644|fs.FileMode(h.Mode)&0o111)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		files++
	}
	if files == 0 {
		return fmt.Errorf("%s %s has nothing under %s", p.Name, p.Version, p.Strip)
	}
	return nil
}
