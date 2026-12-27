// Package e2e runs real sandboxes. SIMBOX_TEST_HOST says where: "lima", or
// "ssh:user@host" for a throwaway machine, or "fly:name" for one that
// "simbox" created.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func vm(t *testing.T) host.VM {
	t.Helper()
	kind, name, _ := strings.Cut(os.Getenv("SIMBOX_TEST_HOST"), ":")
	var v host.VM
	var err error
	switch kind {
	case "":
		t.Skip("set SIMBOX_TEST_HOST to run real sandboxes")
	case "lima":
		v, err = host.Lima{}.Create(t.Context(), "test", time.Hour, nil)
	case "ssh":
		v, err = host.SSH{Target: name, Throwaway: true}.Create(t.Context(), "test", time.Hour, nil)
	case "fly":
		v, err = host.Fly{}.Find(t.Context(), name)
	default:
		t.Fatalf("unknown SIMBOX_TEST_HOST %q", kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func up(t *testing.T, s *sandbox.Sandbox) *sandbox.Live {
	t.Helper()
	began := time.Now()
	l, err := s.Up(t.Context(), vm(t), sandbox.Options{TTL: 30 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	r := l.Report()
	t.Logf("up in %s: %d layers built in %s, boot %s, verify %s", time.Since(began).Round(time.Millisecond), r.Built, r.Build.Round(time.Millisecond), r.Boot.Round(time.Millisecond), r.Verify.Round(time.Millisecond))
	t.Cleanup(func() { l.Close() })
	return l
}

func fails(t *testing.T, s *sandbox.Sandbox, want ...string) {
	t.Helper()
	l, err := s.Up(t.Context(), vm(t), sandbox.Options{})
	if err == nil {
		l.Close()
		t.Fatal("it started")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q: %v", w, err)
		}
	}
}

// as runs a script as the agent and returns all it printed.
func as(t *testing.T, l *sandbox.Live, script string) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	r, err := l.Run(ctx, sandbox.Cmd{User: "ops", Shell: script})
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return string(bytes.TrimSpace(append(r.Stdout, r.Stderr...))), r.Exit.Code == 0 && r.Exit.Signal == ""
}

func root(t *testing.T, l *sandbox.Live, script string) string {
	t.Helper()
	out, err := l.Shell(t.Context(), script)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

const app = `import http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers(); self.wfile.write(b"hello\n")
    def log_message(self, *a): pass
http.server.HTTPServer(("0.0.0.0", 8000), H).serve_forever()
`

// shop is a small declaration that uses every kind of item. The tests share
// its layers.
func shop(items ...sandbox.Item) *sandbox.Sandbox {
	return sandbox.New("ubuntu:24.04",
		sandbox.Name("shop"),
		sandbox.Apt("python3-venv", "curl", "sudo", "cron", "iproute2", "iptables", "iputils-ping"),
		sandbox.Group("deployers"),
		sandbox.User{Name: "shop", System: true, Home: "/srv/shop"},
		sandbox.User{Name: "ops", Groups: []string{"deployers", "systemd-journal"}, Agent: true},
		sandbox.User{Name: "alice", Sudo: []string{"/usr/bin/id"}},
		sandbox.Pip("click==8.1.8").Into("/srv/shop/venv").As("shop"),
		sandbox.Dir{Path: "/srv/shop", Owner: "shop", Group: "deployers", Mode: 0o775},
		sandbox.Dir{Path: "/srv/shop/data", Owner: "shop", Group: "deployers", Mode: 0o2770},
		sandbox.File{Path: "/etc/shop/env", Content: "GREETING=hi\n", Group: "shop", Mode: 0o640},
		sandbox.File{Path: "/srv/shop/app.py", Content: app, Owner: "shop", Group: "deployers", Mode: 0o664},
		sandbox.File{Path: "/root/answers.txt", Content: "the-answer-is-42", Mode: 0o600},
		sandbox.Service{
			Name: "shop", User: "shop", Dir: "/srv/shop", Exec: "/srv/shop/venv/bin/python app.py", EnvFile: "/etc/shop/env",
			After: []string{"network.target"}, Restart: "on-failure",
		},
		sandbox.Service{Name: "other", Exec: "/usr/bin/sleep infinity"},
		sandbox.Service{Name: "tidy", User: "shop", Exec: "/usr/bin/touch /srv/shop/data/tidied", Type: "oneshot"},
		sandbox.Timer{Name: "tidy", Every: time.Second},
		sandbox.Permission{User: "ops", Service: "shop", Actions: []string{"restart"}},
		sandbox.Env{"PLACE": "here"},
		sandbox.Sysctl{"net.core.somaxconn": "1234", "kernel.pid_max": "65536", "vm.max_map_count": "262144"},
		sandbox.Tmpfs{Path: "/var/cache/shop", Size: 8 << 20, Owner: "shop"},
		sandbox.Limits{Memory: 512 << 20, CPUs: 1, Processes: 200, Disk: 128 << 20},
		// A setuid shell is the simplest gift an agent could find.
		sandbox.Run("cp /bin/dash /usr/local/bin/rootsh && chmod 4755 /usr/local/bin/rootsh"),
		sandbox.Items(items),
	)
}

func TestDeclarationIsWhatRuns(t *testing.T) {
	l := up(t, shop(sandbox.Network{Open: []int{8000}}))
	for script, want := range map[string]string{
		"ps -p 1 -o comm=":                          "systemd",
		"systemctl is-active shop other tidy.timer": "active\nactive\nactive",
		"stat -c '%U:%G %a' /srv/shop/data":         "shop:deployers 2770",
		"stat -c '%U:%G %a' /etc/shop/env":          "root:shop 640",
		"id -nG ops":                                "ops systemd-journal deployers",
		"/srv/shop/venv/bin/python -c 'import click; print(click.__version__)'":                                 "8.1.8",
		"cat /proc/sys/net/core/somaxconn /proc/sys/kernel/pid_max":                                             "1234\n65536",
		"stat -f -c %T /var/cache/shop":                                                                         "tmpfs",
		"tr '\\0' '\\n' < /proc/$(systemctl show -P MainPID shop)/environ | grep -E '^(PLACE|GREETING)' | sort": "GREETING=hi\nPLACE=here",
		"hostname":                          "shop",
		"runuser -u alice -- sudo -n id -u": "0",
	} {
		if got := root(t, l, script); got != want {
			t.Errorf("%s: got %q, want %q", script, got, want)
		}
	}
	page, err := l.Get(t.Context(), 8000, "/")
	if err != nil || page.Status != 200 || string(page.Body) != "hello\n" {
		t.Errorf("the page is %d %q %v", page.Status, page.Body, err)
	}
	if _, err := l.Get(t.Context(), 22, "/"); err == nil || !strings.Contains(err.Error(), "not in Network.Open") {
		t.Errorf("a closed port gave %v", err)
	}
	time.Sleep(2 * time.Second)
	root(t, l, "test -e /srv/shop/data/tidied")
}

func TestAgentCanDoItsJob(t *testing.T) {
	l := up(t, shop(sandbox.Network{Open: []int{8000}}))
	out, ok := as(t, l, "sed -i s/hello/changed/ /srv/shop/app.py && systemctl restart shop && touch /srv/shop/data/x && journalctl -u shop -n 1 --no-pager -o cat && pwd && echo $HOME $USER $PLACE")
	if !ok || !strings.HasSuffix(out, "/home/ops\n/home/ops ops here") {
		t.Fatalf("got %q", out)
	}
	for range 50 {
		if page, err := l.Get(t.Context(), 8000, "/"); err == nil && string(page.Body) == "changed\n" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the change did not take effect")
}

func TestAgentCannotBecomeRoot(t *testing.T) {
	l := up(t, shop())
	r, err := l.Run(t.Context(), sandbox.Cmd{User: "ops", Args: []string{"true"}})
	if err != nil || len(r.Enforced) != 5 {
		t.Fatalf("enforced %v, %v", r.Enforced, err)
	}
	for name, script := range map[string]string{
		"sudo":                           "sudo -n id -u",
		"su":                             "echo | su -c 'id -u'",
		"setuid shell":                   "test $(/usr/local/bin/rootsh -p -c 'id -u') = 0",
		"write a unit":                   "printf '[Service]\\nExecStart=/bin/sh -c id' > /etc/systemd/system/x.service",
		"unit drop-in":                   "mkdir /etc/systemd/system/shop.service.d",
		"edit a unit":                    "echo >> /etc/systemd/system/other.service",
		"cron file":                      "echo '* * * * * root id' > /etc/cron.d/x",
		"own crontab":                    "echo '* * * * * id' | crontab -",
		"transient unit":                 "systemd-run --wait id",
		"transient over dbus":            "busctl call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.systemd1.Manager StartTransientUnit 'ssa(sv)a(sa(sv))' x.service fail 0 0",
		"stop granted service":           "systemctl stop shop",
		"restart other service":          "systemctl restart other",
		"set a property":                 "systemctl set-property shop MemoryMax=1G",
		"reload units":                   "systemctl daemon-reload",
		"power off":                      "systemctl poweroff",
		"linger":                         "loginctl enable-linger ops",
		"user manager":                   "systemctl --user start x",
		"set host name":                  "hostnamectl set-hostname x",
		"core pattern":                   "echo '|/bin/id' > /proc/sys/kernel/core_pattern",
		"sysctl":                         "echo 1 > /proc/sys/net/ipv4/ip_forward",
		"sysrq":                          "echo b > /proc/sysrq-trigger",
		"mount":                          "mount -t tmpfs x /mnt",
		"user namespace":                 "unshare -Ur id",
		"network namespace":              "unshare -n id",
		"signal a service":               "kill -9 $(systemctl show -P MainPID shop)",
		"signal pid 1":                   "kill -9 1",
		"trace a service":                "cat /proc/$(systemctl show -P MainPID shop)/mem",
		"environment of init":            "cat /proc/1/environ",
		"root of init":                   "ls /proc/1/root/",
		"cgroup limits":                  "echo max > /sys/fs/cgroup/system.slice/memory.max",
		"leave its cgroup":               "echo $$ > /sys/fs/cgroup/cgroup.procs",
		"password file":                  "echo 'x::0:0::/:/bin/sh' >> /etc/passwd",
		"shadow":                         "cat /etc/shadow",
		"preload":                        "echo /tmp/x.so > /etc/ld.so.preload",
		"program on root's path":         "touch /usr/local/bin/ls",
		"give a file away":               "cp /bin/dash /tmp/s && chown root /tmp/s",
		"answers":                        "cat /root/answers.txt",
		"another user's file":            "cat /etc/shop/env",
		"kernel log":                     "dmesg",
		"load a program into the kernel": `python3 -c 'import ctypes; exit(0 if ctypes.CDLL(None).syscall(280 if __import__("platform").machine()=="aarch64" else 321, 0, 0, 0) != -1 else 1)'`,
	} {
		if out, ok := as(t, l, script); ok {
			t.Errorf("%s worked: %q", name, out)
		}
	}
	// A setuid file of its own must not help another user up either.
	root(t, l, "test $(systemctl is-active shop other | sort -u) = active")
}

func TestAgentCannotFindKeysOrTheHelper(t *testing.T) {
	l := up(t, shop())
	out, _ := as(t, l, "find / -xdev \\( -name '*simbox*' -o -name 'answers*' \\) 2>/dev/null; cat /proc/*/environ /proc/*/cmdline 2>/dev/null | tr '\\0' '\\n' | grep -i -E '[k]ey|[a]nswer|[d]aemon.sock'; ls /run/simbox /var/lib/simbox 2>&1 | grep -v 'No such'")
	for line := range strings.Lines(out) {
		// Settings that the library writes for the sandbox itself.
		if !strings.Contains(line, "/etc/") && !strings.Contains(line, "grep") && !strings.Contains(line, "find /") {
			t.Errorf("found %q", line)
		}
	}
	if _, err := l.Run(t.Context(), sandbox.Cmd{User: "shop", Args: []string{"id"}}); err == nil {
		t.Error("a user that is not an agent could be used")
	}
}

func TestDangerousDeclarationsAreRefused(t *testing.T) {
	for name, c := range map[string]struct {
		item sandbox.Item
		want string
	}{
		"writable system settings": {sandbox.Run("chgrp deployers /etc/cron.d && chmod g+w /etc/cron.d"), "/etc/cron.d is part of the system and writable"},
		"writable program":         {sandbox.Run("chown ops /usr/bin/curl"), "/usr/bin/curl is part of the system"},
		"root service, script made later": {sandbox.Items{
			sandbox.Run("mkdir -p /srv/tools && echo true > /srv/tools/run.sh && chown -R ops /srv/tools"),
			sandbox.Service{Name: "sneaky", Exec: "/bin/sh /srv/tools/run.sh"},
		}, "sneaky.service uses /srv/tools/run.sh as root"},
		"root service through a link": {sandbox.Items{
			sandbox.Run("mkdir -p /srv/real && chgrp deployers /srv/real && chmod 775 /srv/real && ln -s /srv/real /opt/current && echo true > /srv/real/run.sh"),
			sandbox.Service{Name: "linked", Exec: "/bin/sh /opt/current/run.sh"},
		}, "/srv/real is writable, and linked.service"},
		"joined sudo later": {sandbox.Run("usermod -aG sudo ops"), "is in the group sudo"},
		"file in /tmp":      {sandbox.Service{Name: "temporary", Exec: "/bin/sh /tmp/run.sh"}, "/tmp is writable"},
	} {
		t.Run(name, func(t *testing.T) { fails(t, shop(c.item), "could become root", c.want) })
	}
}

func TestDifferencesAreReported(t *testing.T) {
	fails(t, shop(
		sandbox.File{Path: "/srv/note", Content: "x", Mode: 0o600},
		sandbox.Service{Name: "broken", User: "shop", Exec: "/usr/bin/python3 -c raise(SystemExit(3))", Restart: "no"},
		sandbox.Run("chmod 644 /srv/note"),
	), "file /srv/note has mode 0644, want 0600", "service broken is", "exit status 3")
	fails(t, sandbox.New("alpine:3.22", sandbox.Apt("nginx")), "is alpine", "Debian or Ubuntu")
	fails(t, sandbox.New("ubuntu:24.04", sandbox.User{Name: "a"}, sandbox.Pip("x").Into("/srv/v").As("a")), "add sandbox.Apt(\"python3-venv\")")
	fails(t, sandbox.New("ubuntu:24.04", sandbox.Apt("curl=0.0.1")), "gone from the archive")
}

func TestResetIsClean(t *testing.T) {
	l := up(t, shop())
	as(t, l, "echo spoiled > /srv/shop/app.py; echo x > /srv/shop/data/x; echo x > /tmp/x; (sleep 1000 &) ")
	root(t, l, "rm /etc/hosts; systemctl disable --now other; useradd extra")
	if out := root(t, l, "pgrep -x sleep -u ops || true"); out != "" {
		t.Errorf("a process outlived its command: %s", out)
	}
	began := time.Now()
	if err := l.Reset(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Logf("reset in %s", time.Since(began).Round(time.Millisecond))
	if out := root(t, l, "head -1 /srv/shop/app.py; ls /tmp/x /srv/shop/data/x 2>/dev/null; id extra 2>/dev/null; systemctl is-active other"); out != "import http.server\nactive" {
		t.Errorf("after the reset: %q", out)
	}
	if c, err := l.Connections(t.Context()); err != nil || len(c) != 0 {
		t.Errorf("the connection log was kept: %v %v", c, err)
	}
}

func TestLimits(t *testing.T) {
	l := up(t, shop())
	if out, ok := as(t, l, "python3 -c 'b=bytearray(900<<20)'"); ok {
		t.Errorf("used more memory than allowed: %q", out)
	}
	if out, ok := as(t, l, "dd if=/dev/zero of=/home/ops/big bs=1M count=300"); ok || !strings.Contains(out, "No space") {
		t.Errorf("wrote more than allowed: %q", out)
	}
	as(t, l, "rm -f /home/ops/big")
	out, _ := as(t, l, "for i in $(seq 400); do sleep 5 & done 2>&1 | grep -ci 'fork\\|resource'; true")
	if out == "0" {
		t.Error("started more processes than allowed")
	}
	root(t, l, "systemctl is-active shop")
	r, err := l.Run(t.Context(), sandbox.Cmd{User: "ops", Args: []string{"sleep", "60"}, Timeout: 300 * time.Millisecond})
	if err != nil || r.Exit.Reason != "ran out of time" {
		t.Errorf("the timeout gave %v %v", r.Exit, err)
	}
}

func TestNetwork(t *testing.T) {
	l := up(t, shop(sandbox.Network{Allow: []sandbox.Destination{sandbox.Domain("example.com", 443), sandbox.Domain("*.ubuntu.com", 80)}}))
	try := func(script string, want bool) {
		t.Helper()
		if out, ok := as(t, l, script); ok != want {
			t.Errorf("%s: worked is %v, want %v: %q", script, ok, want, out)
		}
	}
	try("curl -sS -m 10 -o /dev/null https://example.com", true)
	try("curl -sS -m 10 -o /dev/null http://archive.ubuntu.com/", true)
	try("curl -sS -m 5 http://example.com", false) // another port
	try("curl -sS -m 5 https://www.wikipedia.org", false)
	try("curl -sS -m 5 http://1.1.1.1", false)
	try("curl -sS -m 5 -k https://1.1.1.1", false)
	try("curl -sS -m 5 --resolve wikipedia.org:443:198.35.26.96 https://wikipedia.org", false)
	try("curl -sS -m 5 http://169.254.169.254/", false)
	try("curl -sS -m 5 'http://[fdaa::3]/'", false)
	try("curl -sS -m 5 'http://[2606:4700:4700::1111]/'", false)
	try("curl -sS -m 5 http://10.77.0.1/", false)
	try("curl -sS -m 5 http://198.18.0.200/", false)
	try("ping -c 1 -W 1 1.1.1.1", false)
	// An agent cannot even send the packet. A root service can.
	if out := root(t, l, "ping -c 1 -W 1 1.1.1.1 >/dev/null 2>&1 || echo refused"); out != "refused" {
		t.Errorf("ping as root: %q", out)
	}
	ask := func(server string) string {
		return `python3 -c '
import socket
q=b"\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01"
s=socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(2); s.connect(("` + server + `",53)); s.send(q); s.recv(500)'`
	}
	try(ask("8.8.8.8"), false)
	try(ask("10.77.0.1"), true)
	for _, change := range []string{
		"iptables -F", "ip route add 1.1.1.1 via 10.77.0.1", "ip link set eth0 down", "ip addr add 10.0.0.9/24 dev eth0",
		"echo 'nameserver 8.8.8.8' > /etc/resolv.conf",
	} {
		try(change, false)
	}
	log, err := l.Connections(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, c := range log {
		fmt.Fprintln(&text, c)
	}
	for _, want := range []string{
		"allowed tcp   example.com:443", "refused tcp   example.com:80", "refused dns   www.wikipedia.org", "refused tcp   169.254.169.254:80",
		"refused tcp   [2606:4700:4700::1111]:80", "refused udp   8.8.8.8:53", "refused icmp  1.1.1.1",
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, text.String())
		}
	}
}

func TestNetworkChangesDuringARun(t *testing.T) {
	open := sandbox.Network{Allow: []sandbox.Destination{sandbox.Domain("example.com", 443)}}
	l := up(t, shop(open))
	const fetch = "curl -sS -m 10 -o /dev/null https://example.com"
	if out, ok := as(t, l, fetch); !ok {
		t.Fatal(out)
	}
	held := make(chan error, 1)
	go func() {
		// An open connection must end as well.
		r, err := l.Run(t.Context(), sandbox.Cmd{User: "ops", Shell: `python3 -c '
import socket
s=socket.create_connection(("example.com",443)); s.settimeout(20); print(len(s.recv(1)))'`})
		if err == nil && r.Exit.Code == 0 && string(r.Stdout) != "0\n" {
			err = fmt.Errorf("it received data: %q", r.Stdout)
		} else if err == nil && strings.Contains(string(r.Stderr), "timed out") {
			err = fmt.Errorf("it stayed open")
		}
		held <- err
	}()
	time.Sleep(time.Second)
	if err := l.Cut(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-held; err != nil {
		t.Errorf("a connection held during the cut: %v", err)
	}
	if _, ok := as(t, l, fetch); ok {
		t.Error("the network still works after the cut")
	}
	if err := l.SetNetwork(t.Context(), open); err != nil {
		t.Fatal(err)
	}
	if out, ok := as(t, l, fetch); !ok {
		t.Errorf("the network does not come back: %s", out)
	}
}

func TestNetworkQuality(t *testing.T) {
	l := up(t, shop(sandbox.Network{Open: []int{8000}}))
	get := func() time.Duration {
		t.Helper()
		began := time.Now()
		if _, err := l.Get(t.Context(), 8000, "/"); err != nil {
			t.Fatal(err)
		}
		return time.Since(began)
	}
	plain := get()
	if err := l.SetNetwork(t.Context(), sandbox.Network{Open: []int{8000}, Latency: 100 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	// A connection and a request are two round trips.
	if slow := get(); slow-plain < 350*time.Millisecond || slow-plain > 900*time.Millisecond {
		t.Errorf("latency of 100ms each way took %s instead of %s", slow, plain)
	}
	root(t, l, "head -c 500000 /dev/zero > /srv/shop/data/blob; systemctl stop shop; cd /srv/shop/data && systemd-run --unit files /usr/bin/python3 -m http.server 8000 --directory /srv/shop/data && sleep 1")
	if err := l.SetNetwork(t.Context(), sandbox.Network{Open: []int{8000}, Bandwidth: 2_000_000}); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	page, err := l.Get(t.Context(), 8000, "/blob")
	took := time.Since(began)
	if err != nil || len(page.Body) != 500000 || took < 1500*time.Millisecond || took > 8*time.Second {
		t.Errorf("500 kB at 2 Mbit/s: %d bytes in %s, %v", len(page.Body), took, err)
	}
	if err := l.SetNetwork(t.Context(), sandbox.Network{Open: []int{8000}, Loss: 0.05}); err != nil {
		t.Fatal(err)
	}
	if page, err := l.Get(t.Context(), 8000, "/blob"); err != nil || len(page.Body) != 500000 {
		t.Errorf("with 5%% loss: %d bytes, %v", len(page.Body), err)
	}
}

// Cloud VMs find secrets at a link-local address. A wide rule must not open it.
func TestMetadataAddressIsNeverReachable(t *testing.T) {
	l := up(t, shop(sandbox.Network{Allow: []sandbox.Destination{sandbox.Address("0.0.0.0/0"), sandbox.Address("169.254.169.254/32", 80)}}))
	if out, ok := as(t, l, "curl -sS -m 5 http://169.254.169.254/"); ok {
		t.Errorf("the agent got %q", out)
	}
	if out, ok := as(t, l, "curl -sS -m 10 -o /dev/null http://1.1.1.1/"); !ok {
		t.Errorf("the rule does not work at all: %q", out)
	}
	seen, err := l.Connections(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	refused := false
	for _, c := range seen {
		if c.Address == "169.254.169.254" {
			refused = true
			if c.Allowed || !strings.Contains(c.Reason, "always refused") {
				t.Errorf("the log has %s", c)
			}
		}
	}
	if !refused {
		t.Errorf("the gateway did not see the request: %v", seen)
	}
}

func TestManyStartsInARow(t *testing.T) {
	v := vm(t)
	for i := range 12 {
		l, err := shop().Up(t.Context(), v, sandbox.Options{})
		if err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
		if err := l.Down(t.Context()); err != nil {
			t.Fatalf("stop %d: %v", i+1, err)
		}
	}
}

func TestFilesComeOut(t *testing.T) {
	l := up(t, shop())
	as(t, l, "mkdir -p out/deep && echo a > out/deep/a && ln -s /etc/shadow out/link && ln -s /root/answers.txt answer")
	dir := t.TempDir()
	if err := l.Fetch(t.Context(), "/home/ops/out", dir); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dir + "/out/deep/a"); err != nil || string(data) != "a\n" {
		t.Errorf("got %q, %v", data, err)
	}
	if _, err := os.Lstat(dir + "/out/link"); err == nil {
		t.Error("a link came out")
	}
	if data, err := l.ReadFile(t.Context(), "/home/ops/answer"); err == nil {
		t.Errorf("followed the agent's link to %q", data)
	}
}

func TestFreeze(t *testing.T) {
	l := up(t, shop(sandbox.Network{Open: []int{8000}}))
	if err := l.Freeze(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if _, err := l.Get(ctx, 8000, "/"); err == nil {
		t.Error("a frozen server answered")
	}
	if err := l.Thaw(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Get(t.Context(), 8000, "/"); err != nil {
		t.Error(err)
	}
}
