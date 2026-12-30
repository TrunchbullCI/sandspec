package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
)

// lockEntry is what one request resolved to. When the declaration changes the
// request, the entry no longer applies and is resolved again.
type lockEntry struct {
	Request string   `json:"request"`
	Lines   []string `json:"lines"`
}

// lockSet holds the entries of one architecture.
type lockSet map[string]lockEntry

func (l lockSet) get(name, request string) ([]string, bool) {
	e, ok := l[name]
	if !ok || e.Request != request || len(e.Lines) == 0 {
		return nil, false
	}
	return e.Lines, true
}

func readLock(name string) (map[string]lockSet, error) {
	if name == "" {
		return map[string]lockSet{}, nil
	}
	data, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]lockSet{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock file: %w", err)
	}
	var all map[string]lockSet
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("lock file %s: %w; delete it to resolve versions again", name, err)
	}
	return all, nil
}

// requests names the request behind every record of a declaration.
func (s *spec) requests(arch string) (map[string]string, error) {
	requests := map[string]string{"base": s.base, aptRecord: s.system(nil).Request}
	for _, i := range s.installs {
		requests[i.manager+":"+i.dir] = hash(i.manager, i.packages, i.dir, i.user)
	}
	for _, h := range s.harnesses {
		pkg, err := h.Agent.Install(arch)
		if err != nil {
			return nil, err
		}
		requests["harness:"+h.Agent.Name()] = hash(pkg)
	}
	return requests, nil
}

// lockFiles is held while one is changed, because sandboxes start in parallel.
var lockFiles sync.Mutex

// writeLock records what a build resolved, if anything is new.
func (s *spec) writeLock(arch, base string, records map[string]string) error {
	if s.lockFile == "" {
		return nil
	}
	lockFiles.Lock()
	defer lockFiles.Unlock()
	all, err := readLock(s.lockFile)
	if err != nil {
		return err
	}
	requests, err := s.requests(arch)
	if err != nil {
		return err
	}
	set := lockSet{}
	// Other agents that this sandbox was run with keep their entries.
	for name, e := range all[arch] {
		if strings.HasPrefix(name, "harness:") {
			set[name] = e
		}
	}
	for name, request := range requests {
		text := records[name]
		if name == "base" {
			text = base
		}
		set[name] = lockEntry{Request: request, Lines: strings.Split(strings.TrimRight(text, "\n"), "\n")}
	}
	before, _ := json.Marshal(all[arch])
	after, _ := json.Marshal(set)
	if string(before) == string(after) {
		return nil
	}
	all[arch] = set
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	// Renamed into place, so nobody reads half of it.
	next := s.lockFile + ".new"
	if err := errors.Join(os.WriteFile(next, append(data, '\n'), 0o644), os.Rename(next, s.lockFile)); err != nil {
		return fmt.Errorf("lock file: %w", err)
	}
	return nil
}
