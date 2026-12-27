// Command simbox is the helper that runs sandboxes on Linux. The library puts
// it on a host and starts it by itself. People use it to check a machine and to
// see or remove what is running.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/TrunchbullCI/sandspec/cli"
)

const usage = `usage: simbox doctor [-json]
       simbox list [--host fly|aws|gcp|lima|ssh:USER@HOST]
       simbox down --all [--host ...]
       simbox prepare

doctor checks whether this machine can run sandboxes and says what to fix.
list and down only touch what this tool created.
prepare moves unused cgroup v1 controllers to v2 until the next boot. Only
machines where doctor asks for it need it, such as Fly Machines.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "doctor":
		os.Exit(doctor(len(os.Args) > 2 && os.Args[2] == "-json"))
	case "list", "down":
		os.Exit(cli.Run(context.Background(), nil, os.Args[1:], os.Stdout, os.Stderr))
	default:
		if !platform(os.Args[1]) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
	}
}
