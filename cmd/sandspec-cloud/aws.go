package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

// stack is an installation of deploy/aws/template.yaml.
type stack struct {
	name, region           string
	keeper, bucket, secret string
}

type runnerState struct{ Run, State, Reason string }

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

func (s *stack) aws(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if s.region != "" {
		args = append(args, "--region", s.region)
	}
	return tool(ctx, input, "aws", append(args, "--no-cli-pager")...)
}

func findStack(ctx context.Context, name, region string) (*stack, error) {
	s := &stack{name: name, region: region}
	out, err := s.aws(ctx, nil, "cloudformation", "describe-stacks", "--stack-name", name, "--output", "json")
	if err != nil {
		return nil, fmt.Errorf("find the stack %s; --stack and --region choose another: %w", name, err)
	}
	var got struct {
		Stacks []struct {
			Outputs []struct{ OutputKey, OutputValue string }
		}
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, err
	}
	if len(got.Stacks) == 1 {
		for _, o := range got.Stacks[0].Outputs {
			switch o.OutputKey {
			case "Keeper":
				s.keeper = o.OutputValue
			case "Bucket":
				s.bucket = o.OutputValue
			case "Secret":
				s.secret = o.OutputValue
			}
		}
	}
	if s.keeper == "" || s.bucket == "" || s.secret == "" {
		return nil, fmt.Errorf("the stack %s is not a finished installation of sandspec", name)
	}
	return s, nil
}

// ask sends an event to the keeper.
func (s *stack) ask(ctx context.Context, event map[string]any, answer any) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "sandspec-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "answer")
	meta, err := s.aws(ctx, data, "lambda", "invoke", "--function-name", s.keeper, "--cli-binary-format", "raw-in-base64-out",
		"--payload", "file:///dev/stdin", "--output", "json", file)
	if err != nil {
		return err
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var failed struct{ FunctionError string }
	if err := json.Unmarshal(meta, &failed); err != nil {
		return err
	}
	if failed.FunctionError != "" {
		var e struct {
			Message string `json:"errorMessage"`
		}
		_ = json.Unmarshal(text, &e)
		return fmt.Errorf("the stack refused: %s", e.Message)
	}
	return json.Unmarshal(text, answer)
}

func (s *stack) start(ctx context.Context, j cloudjob.Job) error {
	return s.ask(ctx, map[string]any{"action": "start", "job": j}, new(struct{}))
}

func (s *stack) stop(ctx context.Context, id string) (int, error) {
	var got struct{ Stopped int }
	err := s.ask(ctx, map[string]any{"action": "stop", "run": id}, &got)
	return got.Stopped, err
}

func (s *stack) runners(ctx context.Context) (map[string]runnerState, error) {
	var got struct{ Runs []runnerState }
	err := s.ask(ctx, map[string]any{"action": "list"}, &got)
	all := map[string]runnerState{}
	for _, r := range got.Runs {
		all[r.Run] = r
	}
	return all, err
}

func (s *stack) url(id, name string) string {
	return "s3://" + s.bucket + "/" + cloudjob.Folder(id) + "/" + name
}

// read returns nothing for a file that does not exist.
func (s *stack) read(ctx context.Context, id, name string) ([]byte, error) {
	found, err := s.objects(ctx, cloudjob.Folder(id)+"/"+name, "Contents[].Key")
	if err != nil || !slices.Contains(found, cloudjob.Folder(id)+"/"+name) {
		return nil, err
	}
	return s.aws(ctx, nil, "s3", "cp", s.url(id, name), "-", "--only-show-errors")
}

func (s *stack) objects(ctx context.Context, prefix, query string) ([]string, error) {
	out, err := s.aws(ctx, nil, "s3api", "list-objects-v2", "--bucket", s.bucket, "--prefix", prefix, "--delimiter", "/", "--query", query, "--output", "json")
	if err != nil {
		return nil, err
	}
	var names []string // null when there are none
	return names, json.Unmarshal(out, &names)
}

// runs returns the IDs of all runs, the newest first.
func (s *stack) runs(ctx context.Context) ([]string, error) {
	found, err := s.objects(ctx, "runs/", "CommonPrefixes[].Prefix")
	var ids []string
	for _, p := range found {
		if id := strings.Trim(strings.TrimPrefix(p, "runs/"), "/"); cloudjob.ValidID(id) {
			ids = append(ids, id)
		}
	}
	// An ID ends with its date, time and a random part.
	when := func(id string) string { return id[max(0, len(id)-len("20060102-150405-abcdef")):] }
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(when(b), when(a)) })
	return ids, err
}

func (s *stack) status(ctx context.Context, id string) (*cloudjob.Status, error) {
	data, err := s.read(ctx, id, "status.json")
	if err != nil || data == nil {
		return nil, err
	}
	st := &cloudjob.Status{}
	return st, json.Unmarshal(data, st)
}

func (s *stack) log(ctx context.Context, id string) (string, error) {
	data, err := s.read(ctx, id, "runner.log")
	return string(data), err
}

func (s *stack) download(ctx context.Context, id, dir string) error {
	_, err := s.aws(ctx, nil, "s3", "sync", s.url(id, "results"), dir, "--only-show-errors")
	return err
}

func (s *stack) keys(ctx context.Context) (map[string]string, error) {
	out, err := s.aws(ctx, nil, "secretsmanager", "get-secret-value", "--secret-id", s.secret, "--query", "SecretString", "--output", "text")
	if err != nil {
		return nil, err
	}
	keys := map[string]string{}
	if json.Unmarshal(out, &keys) != nil {
		return nil, errors.New("the stored keys are not a JSON object of names and texts; fix them in the AWS console")
	}
	return keys, nil
}

// saveKeys passes the keys through a pipe, because arguments are visible to
// every process and files stay behind.
func (s *stack) saveKeys(ctx context.Context, keys map[string]string) error {
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	_, err = s.aws(ctx, data, "secretsmanager", "put-secret-value", "--secret-id", s.secret, "--secret-string", "file:///dev/stdin", "--output", "json")
	return err
}

func (s *stack) remove(ctx context.Context, results bool) error {
	if _, err := s.aws(ctx, nil, "cloudformation", "delete-stack", "--stack-name", s.name); err != nil {
		return err
	}
	if _, err := s.aws(ctx, nil, "cloudformation", "wait", "stack-delete-complete", "--stack-name", s.name); err != nil {
		return fmt.Errorf("the stack is not deleted yet; look at its events in the AWS console: %w", err)
	}
	if !results {
		return nil
	}
	_, err := s.aws(ctx, nil, "s3", "rb", "s3://"+s.bucket, "--force")
	return err
}
