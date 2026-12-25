// Command simbox is the helper that runs sandboxes on Linux. The library
// starts "simbox serve" by itself; people run "simbox doctor".
package main

import (
	"fmt"
	"os"
)

const usage = `usage: simbox doctor [-json]
       simbox prepare

doctor checks whether this machine can run sandboxes and says what to fix.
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
	default:
		if !platform(os.Args[1]) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
	}
}
