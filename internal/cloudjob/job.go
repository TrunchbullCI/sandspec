// Package cloudjob is what the laptop, an installed stack and its runner tell
// each other. A run is a folder in the stack's bucket:
//
//	runs/ID/job.json       what to play, written by the keeper
//	runs/ID/status.json    how far it is, written by the runner
//	runs/ID/runner.log     what the runner printed
//	runs/ID/results/...    the results folder of the comparison
package cloudjob

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Version is the version of Job. A runner refuses others.
const Version = 1

// Job is one comparison to play.
type Job struct {
	Version     int      `json:"version"`
	ID          string   `json:"id"`
	Repository  string   `json:"repository"` // OWNER/NAME on GitHub
	Commit      string   `json:"commit"`
	Directory   string   `json:"directory"` // of the program in the repository, "." for its root
	Scenario    string   `json:"scenario"`  // may be empty when there is only one
	Participant string   `json:"participant"`
	Agents      []string `json:"agents"`  // PROGRAM=MODEL
	Scripts     []string `json:"scripts"` // NAME=SCRIPT
	Attempts    int      `json:"attempts"`
	Parallel    int      `json:"parallel"`
	TTLSeconds  int      `json:"ttl_seconds"` // of each VM
}

// States of a run.
const (
	Starting = "starting"
	Running  = "running"
	Done     = "done"
	Failed   = "failed"
	Stopped  = "stopped"
)

// Status is how far a run is.
type Status struct {
	State    string     `json:"state"`
	Started  time.Time  `json:"started_at"`
	Updated  time.Time  `json:"updated_at"`
	Finished *time.Time `json:"finished_at"`
	Done     int        `json:"attempts_done"`
	Planned  int        `json:"attempts_planned"`
	Error    string     `json:"error,omitempty"`
}

// Folder is where a run is in the bucket.
func Folder(id string) string { return "runs/" + id }

var (
	idRE         = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
	repositoryRE = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$")
	commitRE     = regexp.MustCompile("^[0-9a-f]{40}$")
	nameRE       = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]*$")
	keyRE        = regexp.MustCompile("^[A-Z][A-Z0-9_]*$")
)

// ValidID reports whether an ID can name a run.
func ValidID(id string) bool { return len(id) <= 80 && idRE.MatchString(id) }

// Parse reads a job and checks its form.
func Parse(data []byte) (Job, error) {
	var j Job
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil {
		return j, fmt.Errorf("read the job: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return j, errors.New("read the job: there is more after it")
	}
	return j, j.Validate()
}

// Validate checks the form of a job.
func (j Job) Validate() error {
	var errs []error
	wrong := func(bad bool, format string, args ...any) {
		if bad {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	if j.Version != Version {
		return fmt.Errorf("the job has version %d and this program knows %d; update the stack or this program", j.Version, Version)
	}
	wrong(!ValidID(j.ID), "the ID %q is not valid", j.ID)
	wrong(!repositoryRE.MatchString(j.Repository) || strings.HasSuffix(j.Repository, "/..") || strings.HasSuffix(j.Repository, "/."), "the repository %q is not OWNER/NAME", j.Repository)
	wrong(!commitRE.MatchString(j.Commit), "the commit %q is not a full hash", j.Commit)
	wrong(j.Directory == "" || path.IsAbs(j.Directory) || path.Clean(j.Directory) != j.Directory || j.Directory == ".." || strings.HasPrefix(j.Directory, "../"), "the directory %q is not inside the repository", j.Directory)
	wrong(j.Scenario != "" && !nameRE.MatchString(j.Scenario), "the scenario %q is not a name", j.Scenario)
	wrong(j.Participant != "" && !nameRE.MatchString(j.Participant), "the participant %q is not a name", j.Participant)
	wrong(len(j.Agents)+len(j.Scripts) == 0, "there is nobody to compare")
	wrong(slices.Contains(j.Agents, "") || slices.Contains(j.Scripts, ""), "an agent is empty")
	wrong(j.Attempts < 1 || j.Attempts > 1000, "attempts must be from 1 to 1000")
	wrong(j.Parallel < 1, "parallel must be at least 1")
	wrong(j.TTLSeconds < 300, "a VM needs at least five minutes")
	return errors.Join(errs...)
}

// GitToken is the one stored key that the runner keeps to itself.
const GitToken = "GIT_TOKEN"

// CheckKeyName refuses names that would change how programs run.
func CheckKeyName(name string) error {
	if !keyRE.MatchString(name) {
		return fmt.Errorf("the key name %q needs capital letters, digits and underscores", name)
	}
	for _, p := range []string{"AWS_", "CLOUDSDK_", "GOOGLE_APPLICATION_", "ECS_", "GO", "SIMBOX_", "SANDSPEC_", "LD_", "SSH_"} {
		if strings.HasPrefix(name, p) && name != "GOOGLE_API_KEY" {
			return fmt.Errorf("the key name %q is reserved", name)
		}
	}
	if slices.Contains([]string{"PATH", "HOME", "TMPDIR", "SHELL", "USER", "CGO_ENABLED"}, name) || strings.HasPrefix(name, "GIT_") && name != GitToken {
		return fmt.Errorf("the key name %q is reserved", name)
	}
	return nil
}
