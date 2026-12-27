package box

import (
	"fmt"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"github.com/elastic/go-seccomp-bpf/arch"
	docker "github.com/moby/profiles/seccomp"
	"github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
)

// installFilter applies Docker's default seccomp profile, for a process
// without capabilities, to every thread. The profile allows a list of system
// calls and refuses the rest, including the ones that create namespaces.
func installFilter() error {
	policy, err := policy()
	if err == nil {
		err = seccomp.LoadFilter(seccomp.Filter{
			NoNewPrivs: true, Flag: seccomp.FilterFlagTSync, Policy: *policy,
		})
	}
	if err != nil {
		return protectionError(backend.Syscalls, err)
	}
	return nil
}

var operations = map[specs.LinuxSeccompOperator]seccomp.Operation{
	specs.OpEqualTo:      seccomp.Equal,
	specs.OpNotEqual:     seccomp.NotEqual,
	specs.OpLessThan:     seccomp.LessThan,
	specs.OpLessEqual:    seccomp.LessOrEqual,
	specs.OpGreaterThan:  seccomp.GreaterThan,
	specs.OpGreaterEqual: seccomp.GreaterOrEqual,
}

// policy translates the profile for a filter that needs no C library. It
// refuses to translate anything it does not understand.
func policy() (*seccomp.Policy, error) {
	profile, err := docker.GetDefaultProfile(&specs.Spec{
		Process: &specs.Process{Capabilities: &specs.LinuxCapabilities{}},
	})
	if err != nil {
		return nil, err
	}
	if profile.DefaultAction != specs.ActErrno {
		return nil, fmt.Errorf("unexpected default action %s", profile.DefaultAction)
	}
	info, err := arch.GetInfo("")
	if err != nil {
		return nil, err
	}
	// The kernel uses the first rule that matches, and one call may not
	// appear twice in a group, so rules are merged by name.
	allowed := map[string]bool{}
	allow := seccomp.SyscallGroup{Action: seccomp.ActionAllow}
	var conditional []seccomp.NameWithConditions
	var groups []seccomp.SyscallGroup
	for _, rule := range profile.Syscalls {
		for _, name := range rule.Names {
			// The two libraries name this call differently on arm64.
			if _, known := info.SyscallNames[name]; !known && name == "newfstatat" {
				name = "fstatat"
			}
			if _, known := info.SyscallNames[name]; !known {
				continue // refused by default
			}
			switch {
			case rule.Action == specs.ActErrno && len(rule.Args) == 0:
				errno := unix.EPERM
				if rule.ErrnoRet != nil {
					errno = unix.Errno(*rule.ErrnoRet)
				}
				groups = append(groups, seccomp.SyscallGroup{
					Names: []string{name}, Action: seccomp.ActionErrno | seccomp.Action(errno),
				})
			case rule.Action != specs.ActAllow:
				return nil, fmt.Errorf("unsupported action %s for %s", rule.Action, name)
			case len(rule.Args) == 0:
				if !allowed[name] {
					allowed[name] = true
					allow.Names = append(allow.Names, name)
				}
			default:
				c, err := conditions(rule.Args)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
				conditional = append(conditional, seccomp.NameWithConditions{Name: name, Conditions: c})
			}
		}
	}
	for _, c := range conditional {
		if !allowed[c.Name] {
			allow.NamesWithCondtions = append(allow.NamesWithCondtions, c)
		}
	}
	return &seccomp.Policy{
		DefaultAction: seccomp.ActionErrno,
		Syscalls:      append(groups, allow),
	}, nil
}

func conditions(args []specs.LinuxSeccompArg) (seccomp.ArgumentConditions, error) {
	var out seccomp.ArgumentConditions
	for _, a := range args {
		c := seccomp.Condition{Argument: uint32(a.Index), Value: a.Value}
		if a.Op == specs.OpMaskedEqual && a.ValueTwo == 0 {
			c.Operation = seccomp.BitsNotSet
		} else if op, ok := operations[a.Op]; ok {
			c.Operation = op
		} else {
			return nil, fmt.Errorf("unsupported condition %s", a.Op)
		}
		out = append(out, c)
	}
	return out, nil
}
