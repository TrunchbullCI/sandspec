package box

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// auditor looks for ways an agent could change what root runs or reads.
type auditor struct {
	name string
	account
	platform []string // names in /etc that came with the system
	found    []string
}

// audit refuses a sandbox in which an agent could become root by changing a
// file. It runs in the finished root filesystem.
func audit(name string, platform []string) error {
	who, err := lookUp(name)
	if err != nil {
		return err
	}
	a := &auditor{name: name, account: who, platform: platform}
	if who.uid == 0 || who.gid == 0 || slices.Contains(who.groups, 0) {
		return fmt.Errorf("the agent %q has root's user or group", name)
	}
	// Groups can also be joined by a package or a Run step.
	for _, g := range []string{"sudo", "wheel", "admin", "docker", "lxd", "disk", "shadow", "kmem", "staff"} {
		if id, err := lookUpGroup(g); err == nil && (who.gid == id || slices.Contains(who.groups, id)) {
			a.report("", "is in the group "+g+", which amounts to root")
		}
	}
	a.walkPlatform()
	if err := a.checkUnits(); err != nil {
		return err
	}
	if len(a.found) == 0 {
		return nil
	}
	const show = 10
	list := a.found
	if len(list) > show {
		list = append(list[:show:show], fmt.Sprintf("and %d more", len(a.found)-show))
	}
	return fmt.Errorf("the agent %q could become root:\n- %s", name, strings.Join(list, "\n- "))
}

func (a *auditor) report(p, why string) {
	line := strings.TrimSpace(p + " " + why)
	if !slices.Contains(a.found, line) {
		a.found = append(a.found, line)
	}
}

func (a *auditor) canWrite(info fs.FileInfo) bool {
	st, ok := info.Sys().(*unix.Stat_t)
	var uid, gid, mode uint32
	if ok {
		uid, gid, mode = st.Uid, st.Gid, uint32(st.Mode)
	} else {
		uid, gid, mode = statOwner(info)
	}
	if int(uid) == a.uid {
		return true // an owner can change the mode
	}
	if int(gid) == a.gid || slices.Contains(a.groups, int(gid)) {
		return mode&0o020 != 0
	}
	return mode&0o002 != 0
}

// walkPlatform covers everything the system itself is made of.
func (a *auditor) walkPlatform() {
	roots := []string{"/usr", "/boot", "/root", "/etc", "/var/spool/cron"}
	for _, r := range append(slices.Clone(roots), "/", "/var", "/var/spool") {
		if info, err := os.Stat(r); err == nil && a.canWrite(info) {
			a.report(r, "is writable")
		}
	}
	for _, r := range roots {
		_ = filepath.WalkDir(r, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if path.Dir(p) == "/etc" && !slices.Contains(a.platform, path.Base(p)) {
				// The author's own settings. Root services that use
				// them are checked separately.
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				return nil // what matters is the target and the directory
			}
			info, err := d.Info()
			if err != nil || !a.canWrite(info) {
				return nil
			}
			if d.IsDir() && info.Mode()&fs.ModeSticky != 0 {
				return nil // nothing in it can be replaced
			}
			a.report(p, "is part of the system and writable")
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		})
	}
}

// uses are the settings of a unit that name files.
var uses = []string{"ExecStart", "ExecStartPre", "ExecStartPost", "ExecReload", "ExecStop", "ExecStopPost", "ExecCondition", "EnvironmentFile", "WorkingDirectory", "RootDirectory"}

// checkUnits finds root services whose files an agent could write.
func (a *auditor) checkUnits() error {
	seen := map[string]bool{}
	for _, dir := range []string{"/etc/systemd/system", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
		units, err := filepath.Glob(dir + "/*.service")
		if err != nil {
			return err
		}
		for _, unit := range units {
			name := path.Base(unit)
			if seen[name] {
				continue
			}
			seen[name] = true
			var text strings.Builder
			for _, f := range append([]string{unit}, dropIns(name)...) {
				data, err := os.ReadFile(f)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
				text.Write(data)
				text.WriteByte('\n')
			}
			for _, p := range rootPaths(text.String()) {
				if at := a.writableOnTheWay(p); at != "" {
					a.report(at, fmt.Sprintf("is writable, and %s uses %s as root", name, p))
				}
			}
		}
	}
	return nil
}

func dropIns(unit string) []string {
	var all []string
	for _, dir := range []string{"/etc", "/usr/lib"} {
		files, _ := filepath.Glob(dir + "/systemd/system/" + unit + ".d/*.conf")
		all = append(all, files...)
	}
	return all
}

// rootPaths returns the files a unit names, if it runs as root.
func rootPaths(text string) []string {
	var paths []string
	root := true
	text = strings.ReplaceAll(text, "\\\n", " ")
	for line := range strings.Lines(text) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch {
		case !ok || strings.HasPrefix(key, "#") || strings.HasPrefix(key, ";"):
		case key == "User":
			root = value == "" || value == "root" || value == "0"
		case key == "DynamicUser":
			root = root && value != "yes" && value != "true" && value != "1"
		case slices.Contains(uses, key):
			for _, word := range strings.Fields(value) {
				word = strings.Trim(strings.TrimLeft(word, "-@:+!|"), `"',;`)
				if _, after, ok := strings.Cut(word, "="); ok {
					word = after // --config=/path
				}
				if path.IsAbs(word) {
					paths = append(paths, path.Clean(word))
				}
			}
		}
	}
	// Lines with + or ! run as root whatever User says, but only files that
	// an author writes use them, and those are declared without them.
	if !root {
		return nil
	}
	return paths
}

// writableOnTheWay returns the first part of a path that the agent could
// change, following links.
func (a *auditor) writableOnTheWay(p string) string {
	for range 16 {
		at := "/"
		again := false
		for part := range strings.SplitSeq(strings.Trim(p, "/"), "/") {
			parent, err := os.Lstat(at)
			if err != nil {
				return ""
			}
			next := path.Join(at, part)
			info, err := os.Lstat(next)
			if a.canWrite(parent) && (err != nil || parent.Mode()&fs.ModeSticky == 0) {
				return at
			}
			if err != nil {
				return ""
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				target, err := os.Readlink(next)
				if err != nil {
					return ""
				}
				if !path.IsAbs(target) {
					target = path.Join(at, target)
				}
				p, again = path.Clean(target+strings.TrimPrefix(p, next)), true
				break
			}
			if a.canWrite(info) && !(info.IsDir() && info.Mode()&fs.ModeSticky != 0) {
				return next
			}
			at = next
		}
		if !again {
			return ""
		}
	}
	return p
}
