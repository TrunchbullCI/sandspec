//go:build !linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/TrunchbullCI/sandspec/backend"
)

func platform(string) bool { return false }

// doctor checks the way to a Linux machine, then asks the helper there.
func doctor(asJSON bool) int {
	args := []string{"doctor"}
	if asJSON {
		args = append(args, "-json")
	}
	argv, err := backend.Helper{}.Command(args...)
	if err != nil {
		fmt.Println("FAIL ", err)
		return 1
	}
	instance := argv[4]
	status, err := exec.Command("limactl", "list", instance, "--format", "{{.Status}}").Output()
	switch {
	case err != nil || len(strings.TrimSpace(string(status))) == 0:
		fmt.Printf("FAIL  there is no Lima instance %q\n      fix: make lima\n", instance)
		return 1
	case strings.TrimSpace(string(status)) != "Running":
		fmt.Printf("FAIL  the Lima instance %q is stopped\n      fix: limactl start %s\n", instance, instance)
		return 1
	}
	if err := exec.Command("limactl", "shell", "--workdir", "/", instance, "sh", "-c", "command -v simbox").Run(); err != nil {
		fmt.Printf("FAIL  the helper is not installed in the Lima instance %q\n      fix: make lima\n", instance)
		return 1
	}
	if !asJSON {
		fmt.Printf("ok    Lima instance %q is running and has the helper\n", instance)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		fmt.Println("FAIL ", err)
		return 1
	}
	return 0
}
