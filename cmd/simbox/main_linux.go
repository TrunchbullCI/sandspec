package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/TrunchbullCI/sandspec/internal/box"
)

// The main goroutine keeps the main thread to itself. Other goroutines move
// their thread into a sandbox's namespaces and throw it away, and the main
// thread cannot be thrown away: it is what /proc/self describes.
func init() { runtime.LockOSThread() }

// platform runs the subcommands that only the library and the helper itself
// use.
func platform(name string) bool {
	switch name {
	case "serve":
		if err := box.Serve(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "prepare":
		done, err := box.Prepare()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(done)
	case "connect", "daemon":
		run := box.Connect
		if name == "daemon" {
			run = box.Daemon
		}
		if err := run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "quit", "status":
		run := box.Quit
		if name == "status" {
			run = box.Status
		}
		if err := run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "init":
		box.Init()
	case "sysinit":
		box.SystemInit()
	case "enter":
		box.Enter()
	case "build":
		box.Build()
	case "probe":
		box.Probe()
	default:
		return false
	}
	return true
}

func doctor(asJSON bool) int {
	checks := box.Doctor()
	code := 0
	for _, c := range checks {
		if !c.OK {
			code = 1
		}
	}
	if asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(checks)
		return code
	}
	for _, c := range checks {
		mark := "ok  "
		if c.Info {
			mark = "info"
		} else if !c.OK {
			mark = "FAIL"
		}
		fmt.Printf("%s  %-22s %s\n", mark, c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Printf("      %s fix: %s\n", strings.Repeat(" ", 22), c.Fix)
		}
	}
	if code != 0 {
		fmt.Println("\nThis machine cannot run sandboxes yet.")
	} else {
		fmt.Println("\nThis machine can run sandboxes.")
	}
	return code
}
