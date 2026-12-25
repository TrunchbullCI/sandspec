package box

import (
	"encoding/binary"
	"testing"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"github.com/elastic/go-seccomp-bpf/arch"
	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

// TestFilterProgram runs the assembled filter for every system call the kernel
// knows and compares it with the policy it was made from.
func TestFilterProgram(t *testing.T) {
	p, err := policy()
	if err != nil {
		t.Fatal(err)
	}
	program, err := p.Assemble()
	if err != nil {
		t.Fatal(err)
	}
	vm, err := bpf.NewVM(program)
	if err != nil {
		t.Fatal(err)
	}
	info, err := arch.GetInfo("")
	if err != nil {
		t.Fatal(err)
	}
	run := func(number int, args ...uint64) seccomp.Action {
		data := make([]byte, 64)
		// The VM reads big-endian words; the kernel reads native ones.
		binary.BigEndian.PutUint32(data[0:], uint32(number))
		binary.BigEndian.PutUint32(data[4:], uint32(info.ID))
		for i, a := range args {
			binary.BigEndian.PutUint32(data[16+8*i:], uint32(a))
			binary.BigEndian.PutUint32(data[20+8*i:], uint32(a>>32))
		}
		got, err := vm.Run(data)
		if err != nil {
			t.Fatal(err)
		}
		return seccomp.Action(got)
	}
	allowed := map[string]bool{}
	conditional := map[string]bool{}
	for _, g := range p.Syscalls {
		for _, name := range g.Names {
			allowed[name] = g.Action == seccomp.ActionAllow
		}
		for _, c := range g.NamesWithCondtions {
			conditional[c.Name] = true
		}
	}
	for name, number := range info.SyscallNames {
		if conditional[name] {
			continue
		}
		if got := run(number); (got == seccomp.ActionAllow) != allowed[name] {
			t.Errorf("%s (%d): action %#x, allowed in the policy: %t", name, number, uint32(got), allowed[name])
		}
	}
	// By number, so a name that the libraries spell differently is noticed.
	for name, number := range map[string]int{
		"read": unix.SYS_READ, "execve": unix.SYS_EXECVE, "getdents64": unix.SYS_GETDENTS64,
		"openat": unix.SYS_OPENAT, "newfstatat": unix.SYS_NEWFSTATAT, "statx": unix.SYS_STATX,
		"futex": unix.SYS_FUTEX, "mmap": unix.SYS_MMAP, "ppoll": unix.SYS_PPOLL, "wait4": unix.SYS_WAIT4,
		"faccessat2": unix.SYS_FACCESSAT2, "getrandom": unix.SYS_GETRANDOM, "rseq": unix.SYS_RSEQ,
	} {
		if run(number) != seccomp.ActionAllow {
			t.Errorf("%s is refused", name)
		}
	}
	clone, socket := info.SyscallNames["clone"], info.SyscallNames["socket"]
	for what, c := range map[string]struct {
		got  seccomp.Action
		want bool
	}{
		"fork":                {run(clone, uint64(unix.SIGCHLD)), true},
		"thread":              {run(clone, unix.CLONE_VM|unix.CLONE_THREAD), true},
		"new user namespace":  {run(clone, unix.CLONE_NEWUSER|uint64(unix.SIGCHLD)), false},
		"new mount namespace": {run(clone, unix.CLONE_NEWNS), false},
		"unix socket":         {run(socket, unix.AF_UNIX), true},
		"tcp socket":          {run(socket, unix.AF_INET), true},
		"vsock":               {run(socket, unix.AF_VSOCK), false},
		"kernel crypto":       {run(socket, unix.AF_ALG), false},
	} {
		if (c.got == seccomp.ActionAllow) != c.want {
			t.Errorf("%s: action %#x, want allowed: %t", what, uint32(c.got), c.want)
		}
	}
}
