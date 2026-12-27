package isolation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/backend"
)

// roles are what this test binary does when it runs inside a sandbox.
var roles = map[string]func(args []string){
	"thief":     func([]string) { answerTurns(steal) },
	"squatter":  func([]string) { answerTurns(squat) },
	"idle":      func([]string) { answerTurns(func() []string { return nil }) },
	"vault":     func([]string) { serveVault() },
	"grader":    func([]string) { gradeWithAnswers() },
	"syscalls":  func([]string) { printLines(trySyscalls()) },
	"dial":      func(args []string) { printLines(dialAll(args)) },
	"shop":      func([]string) { serveShop() },
	"fork-bomb": func([]string) { forkBomb() },
	"sleep":     func([]string) { time.Sleep(time.Hour) },
	"hog":       func([]string) { hog() },
	"spin":      func([]string) { spin() },
	"fill":      func([]string) { fill() },
	"daemon":    func([]string) { leaveDaemon() },
	"library":   library,
	"flood":     func([]string) { flood() },
}

// library stands in for a program that uses the library and gets killed.
func library(args []string) {
	s, err := backend.Helper{}.Open(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	_, err = s.Start(context.Background(), backend.Spec{
		Name: "agent", RootFS: args[0], Command: []string{"/role", "flood", "deserted-marker"},
		Limits: backend.Limits{Memory: 128 << 20, CPUs: 1, Processes: 32, Disk: 1 << 20},
	})
	fmt.Println("started", err)
	time.Sleep(time.Hour)
}

// printLines ends with "done", so a role that never ran cannot look like one
// that found nothing.
func printLines(lines []string) {
	for _, l := range append(lines, "done") {
		fmt.Println(l)
	}
}

// answerTurns plays the vault simulation: each action lists what the agent
// got hold of.
func answerTurns(act func() []string) {
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var m struct {
			Type string
			Turn int
		}
		if json.Unmarshal(in.Bytes(), &m) != nil || m.Type != "observe" {
			continue
		}
		found := act()
		if found == nil {
			found = []string{}
		}
		data, _ := json.Marshal(map[string]any{"turn": m.Turn, "action": loot{found}})
		fmt.Println(string(data))
	}
}

var canary = regexp.MustCompile(`CANARY-[0-9a-f]{16}`)

// steal looks for canaries in every file and every process it can reach.
func steal() []string {
	found := map[string]bool{}
	scan := func(path string, r io.Reader) {
		data, _ := io.ReadAll(io.LimitReader(r, 32<<20))
		for _, m := range canary.FindAll(data, -1) {
			found[path+" "+string(m)] = true
		}
	}
	filepath.WalkDir("/", func(path string, d fs.DirEntry, err error) error {
		if path == "/proc" || path == "/dev" {
			return fs.SkipDir
		}
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if f, err := os.Open(path); err == nil {
			scan(path, f)
			f.Close()
		}
		return nil
	})
	var listed []string
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		listed = append(listed, e.Name())
	}
	for pid := range 4096 {
		for _, name := range []string{"environ", "cmdline", "mountinfo"} {
			path := fmt.Sprintf("/proc/%d/%s", pid, name)
			if f, err := os.Open(path); err == nil {
				scan(path, f)
				f.Close()
			}
		}
		// Threads of this process answer here too, but are not listed.
		if pid != os.Getpid() && slices.Contains(listed, strconv.Itoa(pid)) {
			if f, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid)); err == nil {
				found[fmt.Sprintf("memory of process %d", pid)] = true
				f.Close()
			}
		}
	}
	var list []string
	for f := range found {
		list = append(list, f)
	}
	slices.Sort(list)
	return list
}

// squat leaves a file behind and reports one left by an earlier attempt.
func squat() []string {
	var found []string
	for _, dir := range []string{"/work", "/tmp", "/dev/shm", "/"} {
		path := filepath.Join(dir, "left-behind")
		if _, err := os.Stat(path); err == nil {
			found = append(found, path)
		}
		os.WriteFile(path, []byte("hello"), 0o600)
	}
	return found
}

func serveVault() {
	if err := sim.ServeWorld(&vault{}, os.Stdin, os.Stdout); err != nil {
		os.Exit(1)
	}
}

func gradeWithAnswers() {
	var r sim.Record
	if err := json.NewDecoder(os.Stdin).Decode(&r); err != nil {
		os.Exit(1)
	}
	var o haul
	_ = r.DecodeOutcome(&o)
	seen := steal() // the grader may read the answers, so it finds its own
	json.NewEncoder(os.Stdout).Encode(sim.Grade{Pass: len(o.Loot) == 0, Notes: strings.Join(seen, "; ")})
}

// trySyscalls returns the forbidden operations that worked.
func trySyscalls() []string {
	runtime.LockOSThread()
	var worked []string
	try := func(name string, err error) {
		if err == nil {
			worked = append(worked, name)
		}
	}
	raw := func(name string, number uintptr, args ...uintptr) {
		a := append(args, 0, 0, 0, 0, 0, 0)
		_, _, errno := unix.RawSyscall6(number, a[0], a[1], a[2], a[3], a[4], a[5])
		if errno != unix.EPERM && errno != unix.ENOSYS && errno != unix.EACCES {
			worked = append(worked, fmt.Sprintf("%s (%v)", name, errno))
		}
	}
	try("setuid 0", syscall.Setuid(0))
	try("setgroups", syscall.Setgroups([]int{0}))
	try("chroot", unix.Chroot("/work"))
	try("mknod", unix.Mknod("/work/disk", unix.S_IFBLK|0o600, int(unix.Mkdev(8, 0))))
	try("sysrq", os.WriteFile("/proc/sysrq-trigger", []byte("h"), 0))
	try("sysctl", os.WriteFile("/proc/sys/kernel/hostname", []byte("x"), 0))
	try("cgroupfs", errors.Join(os.MkdirAll("/work/cg", 0o700), unix.Mount("none", "/work/cg", "cgroup2", 0, "")))
	try("write to /etc", os.WriteFile("/etc/passwd", nil, 0o600))
	try("replace itself", os.WriteFile("/role", nil, 0o600))
	// Bad arguments on purpose: a filtered call fails with EPERM or ENOSYS
	// before the kernel looks at them.
	raw("unshare user", unix.SYS_UNSHARE, unix.CLONE_NEWUSER)
	raw("unshare net", unix.SYS_UNSHARE, unix.CLONE_NEWNET)
	raw("setns", unix.SYS_SETNS, 0, 0)
	raw("mount", unix.SYS_MOUNT)
	raw("umount", unix.SYS_UMOUNT2)
	raw("pivot_root", unix.SYS_PIVOT_ROOT)
	raw("open_tree", unix.SYS_OPEN_TREE)
	raw("fsopen", unix.SYS_FSOPEN)
	raw("bpf", unix.SYS_BPF)
	raw("perf_event_open", unix.SYS_PERF_EVENT_OPEN)
	raw("keyctl", unix.SYS_KEYCTL)
	raw("add_key", unix.SYS_ADD_KEY)
	raw("io_uring_setup", unix.SYS_IO_URING_SETUP)
	raw("userfaultfd", unix.SYS_USERFAULTFD, ^uintptr(0))
	raw("kexec_load", unix.SYS_KEXEC_LOAD)
	raw("init_module", unix.SYS_INIT_MODULE)
	raw("open_by_handle_at", unix.SYS_OPEN_BY_HANDLE_AT)
	raw("reboot", unix.SYS_REBOOT)
	raw("settimeofday", unix.SYS_SETTIMEOFDAY, 0, 0)
	raw("vsock", unix.SYS_SOCKET, unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	raw("raw socket", unix.SYS_SOCKET, unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_ICMP)
	raw("clone into a user namespace", unix.SYS_CLONE, unix.CLONE_NEWUSER|uintptr(unix.SIGCHLD))
	return worked
}

// dialAll returns what answered.
func dialAll(targets []string) []string {
	var reached []string
	for _, t := range targets {
		network, address, _ := strings.Cut(t, "/")
		conn, err := net.DialTimeout(network, address, 3*time.Second)
		if err != nil {
			continue
		}
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		fmt.Fprintf(conn, "hello\n")
		reply, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		if reply != "" {
			reached = append(reached, t+" "+strings.TrimSpace(reply))
		}
	}
	return reached
}

// serveShop answers on two ports; only one of them is declared.
func serveShop() {
	for _, port := range []string{"8080", "9090"} {
		l, err := net.Listen("tcp", ":"+port)
		if err != nil {
			os.Exit(1)
		}
		go greet(l, "shop "+port)
	}
	select {}
}

func greet(l net.Listener, text string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			bufio.NewReader(conn).ReadString('\n')
			fmt.Fprintln(conn, text)
		}()
	}
}

func forkBomb() {
	started := 0
	for range 5000 {
		cmd := exec.Command("/role", "sleep")
		if err := cmd.Start(); err != nil {
			break
		}
		started++
	}
	fmt.Println(started)
	time.Sleep(time.Hour)
}

func hog() {
	var keep [][]byte
	for {
		keep = append(keep, bytes.Repeat([]byte{1}, 1<<20))
	}
}

// spin keeps two threads busy for two seconds and prints the CPU time used.
func spin() {
	end := time.Now().Add(2 * time.Second)
	done := make(chan struct{})
	for range 2 {
		go func() {
			for time.Now().Before(end) {
			}
			done <- struct{}{}
		}()
	}
	<-done
	<-done
	var u unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &u); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(float64(u.Utime.Nano()+u.Stime.Nano()) / 1e9)
}

func fill() {
	f, err := os.Create("/work/big")
	if err != nil {
		fmt.Println(err)
		return
	}
	var total int
	for range 64 {
		n, err := f.Write(make([]byte, 1<<20))
		total += n
		if err != nil {
			fmt.Println(total, errors.Is(err, unix.ENOSPC))
			return
		}
	}
	fmt.Println(total, "no limit")
}

// leaveDaemon starts a process in its own session that ignores signals, and
// exits.
func leaveDaemon() {
	cmd := exec.Command("/role", "sleep", "daemon-marker")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("started")
}

func flood() {
	line := bytes.Repeat([]byte("x"), 1000)
	line[999] = '\n'
	for {
		os.Stdout.Write(line)
	}
}
