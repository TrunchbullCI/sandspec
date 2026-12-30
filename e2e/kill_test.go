package e2e

import (
	"testing"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// systemd 255 says that killing a service with several threads failed when it
// has worked.
func TestKillServiceWithThreads(t *testing.T) {
	const busy = "import os, threading, time\nif os.fork() == 0: time.sleep(9999)\nfor _ in range(100): threading.Thread(target=time.sleep, args=(9999,)).start()\nopen('/run/busy', 'w').close()\n"
	l := up(t, shop(
		sandbox.File{Path: "/srv/busy.py", Content: busy},
		sandbox.Service{Name: "busy", Exec: "/usr/bin/python3 /srv/busy.py", Restart: "no"},
	))
	const ready = "until [ -e /run/busy ]; do sleep 0.05; done; "
	for range 10 {
		before := root(t, l, ready+"cat /sys/fs/cgroup$(systemctl show -P ControlGroup busy)/cgroup.procs | wc -l")
		if before != "2" {
			t.Fatalf("the service has %s processes", before)
		}
		if err := sim.KillService("busy")(t.Context(), l); err != nil {
			t.Fatal(err)
		}
		if got := root(t, l, "sleep 0.3; systemctl show -P Result busy; pgrep -fc '^/usr/bin/python3 /srv/busy.py' || true"); got != "signal\n0" {
			t.Fatalf("after it was killed: %q", got)
		}
		root(t, l, "rm /run/busy; systemctl reset-failed busy; systemctl start busy")
	}
	if err := sim.KillService("nothing")(t.Context(), l); err == nil {
		t.Error("a service that does not exist was killed")
	}
}
