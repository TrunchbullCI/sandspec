package box

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

// insideFunctions are what the helper runs in a started sandbox as root.
var insideFunctions = map[string]func(io.Reader, io.Writer) error{"check": checkInside}

type findings struct {
	Problems []string
	Warnings []string
}

func statOwner(info fs.FileInfo) (uid, gid, mode uint32) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Uid, st.Gid, st.Mode
	}
	return 0, 0, 0
}

// checkInside compares the running sandbox with its declaration.
func checkInside(in io.Reader, out io.Writer) error {
	var checks []wire.Check
	if err := json.NewDecoder(in).Decode(&checks); err != nil {
		return err
	}
	f := findings{}
	var units []string
	for _, c := range checks {
		problem := ""
		switch c.Kind {
		case "service":
			units = append(units, c.Name)
			continue
		case "group":
			if _, err := user.LookupGroup(c.Name); err != nil {
				problem = "does not exist"
			}
		case "user":
			problem = checkUser(c)
		case "file":
			problem = checkFile(c)
		case "sysctl":
			data, err := os.ReadFile("/proc/sys/" + strings.ReplaceAll(c.Name, ".", "/"))
			got, want := strings.Join(strings.Fields(string(data)), " "), strings.Join(strings.Fields(c.Want["value"]), " ")
			if err != nil || got != want {
				problem = fmt.Sprintf("is %q, want %q", got, want)
			}
		case "package":
			problem = checkPackage(c)
		default:
			problem = "cannot be checked"
		}
		if problem != "" {
			f.Problems = append(f.Problems, fmt.Sprintf("%s %s %s", c.Kind, c.Name, problem))
		}
	}
	// Once more a moment later, because a service that dies right after its
	// start counts as active until then.
	for i := range 2 {
		if i > 0 && len(units) > 0 && len(f.Problems) == 0 {
			time.Sleep(250 * time.Millisecond)
		}
		if i == 0 || len(f.Problems) == 0 {
			if err := checkServices(checks, units, &f); err != nil {
				return err
			}
		}
	}
	return json.NewEncoder(out).Encode(f)
}

func checkUser(c wire.Check) string {
	u, err := user.Lookup(c.Name)
	if err != nil {
		return "does not exist"
	}
	if want := c.Want["home"]; want != "" && u.HomeDir != want {
		return fmt.Sprintf("has home %s, want %s", u.HomeDir, want)
	}
	if want := c.Want["shell"]; want != "" {
		data, err := os.ReadFile("/etc/passwd")
		if err != nil {
			return err.Error()
		}
		for line := range strings.Lines(string(data)) {
			if f := strings.Split(strings.TrimSpace(line), ":"); f[0] == c.Name && f[len(f)-1] != want {
				return fmt.Sprintf("has shell %s, want %s", f[len(f)-1], want)
			}
		}
	}
	ids, err := u.GroupIds()
	if err != nil {
		return err.Error()
	}
	for name := range strings.SplitSeq(c.Want["groups"], ",") {
		if name == "" {
			continue
		}
		if g, err := user.LookupGroup(name); err != nil || !slices.Contains(ids, g.Gid) {
			return "is not in group " + name
		}
	}
	return ""
}

func checkFile(c wire.Check) string {
	info, err := os.Lstat(c.File.Path)
	if err != nil {
		return "does not exist"
	}
	if info.IsDir() != c.File.Dir {
		return "is of the wrong kind"
	}
	wantUID, wantGID, err := owner(c.File.Owner, c.File.Group)
	if err != nil {
		return err.Error()
	}
	uid, gid, mode := statOwner(info)
	if int(uid) != wantUID || int(gid) != wantGID {
		return fmt.Sprintf("belongs to %d:%d, want %d:%d", uid, gid, wantUID, wantGID)
	}
	if got := mode & 0o7777; got != c.File.Mode {
		return fmt.Sprintf("has mode %04o, want %04o", got, c.File.Mode)
	}
	if c.Want["content"] == "true" {
		if data, err := os.ReadFile(c.File.Path); err != nil || !bytes.Equal(data, c.File.Data) {
			return "has other content"
		}
	}
	return ""
}

func checkPackage(c wire.Check) string {
	out, err := exec.Command("dpkg-query", "-W", "-f", "${db:Status-Status} ${Version}\n", c.Name).Output()
	status, version, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	if err != nil || status != "installed" {
		return "is not installed"
	}
	if want := c.Want["version"]; want != "" && version != want {
		return fmt.Sprintf("has version %s, want %s", version, want)
	}
	return ""
}

func checkServices(checks []wire.Check, units []string, f *findings) error {
	if len(units) > 0 {
		args := append([]string{"show", "--property=Id,LoadState,ActiveState,SubState,Result,NRestarts,ExecMainStatus"}, units...)
		out, err := exec.Command("systemctl", args...).Output()
		if err != nil {
			return fmt.Errorf("systemctl show: %w", err)
		}
		blocks := strings.Split(strings.TrimSpace(string(out)), "\n\n")
		if len(blocks) != len(units) {
			return fmt.Errorf("systemctl described %d of %d units", len(blocks), len(units))
		}
		for i, block := range blocks {
			got := map[string]string{}
			for line := range strings.Lines(block) {
				k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
				got[k] = v
			}
			at := slices.IndexFunc(checks, func(c wire.Check) bool { return c.Kind == "service" && c.Name == units[i] })
			want := checks[at].Want["state"]
			state := got["ActiveState"] + " (" + got["SubState"] + ")"
			problem := ""
			switch {
			case got["LoadState"] != "loaded":
				problem = "is not a unit that systemd can load: " + got["LoadState"]
			case want == "active" && got["ActiveState"] != "active":
				problem = "is " + state
			case want == "active" && got["NRestarts"] != "" && got["NRestarts"] != "0":
				problem = "keeps restarting"
			case want == "succeeded" && got["Result"] != "success":
				problem = "failed: " + got["Result"]
			}
			if problem == "" {
				continue
			}
			if status, _ := strconv.Atoi(got["ExecMainStatus"]); status != 0 {
				problem += fmt.Sprintf(", exit status %d", status)
			}
			if text, _ := exec.Command("journalctl", "-u", units[i], "-n", "8", "--no-pager", "-o", "cat").Output(); len(text) > 0 {
				problem += "\n    " + strings.ReplaceAll(strings.TrimSpace(string(text)), "\n", "\n    ")
			}
			f.Problems = append(f.Problems, "service "+strings.TrimSuffix(units[i], ".service")+" "+problem)
		}
	}
	f.Warnings = nil
	failed, _ := exec.Command("systemctl", "list-units", "--failed", "--plain", "--no-legend", "--no-pager").Output()
	for line := range strings.Lines(string(failed)) {
		if w := strings.Fields(line); len(w) > 0 && !slices.Contains(units, w[0]) {
			f.Warnings = append(f.Warnings, w[0]+" from the base system failed")
		}
	}
	return nil
}
