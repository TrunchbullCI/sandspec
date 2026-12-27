package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

// install is an installation of one of the templates in deploy.
type install interface {
	start(ctx context.Context, j cloudjob.Job) error
	// stop returns how many runners it stopped.
	stop(ctx context.Context, id string) (int, error)
	// runners returns the machines that play or have just played, by run.
	runners(ctx context.Context) (map[string]runnerState, error)
	// runs returns the IDs of all runs, in any order.
	runs(ctx context.Context) ([]string, error)
	// read returns a file of a run, or nothing if it does not exist.
	read(ctx context.Context, id, name string) ([]byte, error)
	download(ctx context.Context, id, dir string) error
	keys(ctx context.Context) (map[string]string, error)
	saveKeys(ctx context.Context, keys map[string]string) error
	// removal says what remove deletes, or why it cannot.
	removal(results bool) (string, error)
	remove(ctx context.Context, results bool) error
}

type runnerState struct{ Run, State, Reason string }

const ended = "STOPPED"

func find(ctx context.Context, o options) (install, error) {
	switch o.cloud {
	case "aws":
		return findAWS(ctx, o.stack, o.region)
	case "gcp":
		return findGCP(ctx, o.stack, o.project, o.region)
	}
	return nil, fmt.Errorf("unknown cloud %q; use aws or gcp", o.cloud)
}

// tool runs a program with the sign-in that it already has. Its error never has
// its output, which can be a secret.
func tool(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(input), &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, fmt.Errorf("the %s command is not installed", name)
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args[:min(2, len(args))], " "), err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}

func parseKeys(data []byte) (map[string]string, error) {
	keys := map[string]string{}
	if json.Unmarshal(data, &keys) != nil {
		return nil, errors.New("the stored keys are not a JSON object of names and texts; fix them in the cloud's console")
	}
	return keys, nil
}

func readStatus(ctx context.Context, in install, id string) (*cloudjob.Status, error) {
	data, err := in.read(ctx, id, "status.json")
	if err != nil || data == nil {
		return nil, err
	}
	st := &cloudjob.Status{}
	return st, json.Unmarshal(data, st)
}

// newest sorts runs by the date and time at the end of their IDs.
func newest(ids []string) []string {
	when := func(id string) string { return id[max(0, len(id)-len("20060102-150405-abcdef")):] }
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(when(b), when(a)) })
	return ids
}
