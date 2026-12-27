// Package testhost finds the machine for tests that run real sandboxes.
package testhost

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/host"
)

// VM returns the machine that SIMBOX_TEST_HOST names: "lima", or
// "ssh:user@host" for a throwaway machine, or "fly:name" for one that "simbox"
// created. Without it the test is skipped.
func VM(t *testing.T, name string) host.VM {
	t.Helper()
	kind, target, _ := strings.Cut(os.Getenv("SIMBOX_TEST_HOST"), ":")
	var vm host.VM
	var err error
	switch kind {
	case "":
		t.Skip("set SIMBOX_TEST_HOST to run real sandboxes")
	case "lima":
		vm, err = host.Lima{}.Create(t.Context(), name, time.Hour, nil)
	case "ssh":
		vm, err = host.SSH{Target: target, Throwaway: true}.Create(t.Context(), name, time.Hour, nil)
	case "fly":
		vm, err = host.Fly{}.Find(t.Context(), target)
	default:
		t.Fatalf("unknown SIMBOX_TEST_HOST %q", kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	return vm
}
