package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// cloud is what the runner needs besides VMs, which the simulation starts.
type cloud interface {
	name() string // of the host in sandspec
	read(ctx context.Context, key string) ([]byte, error)
	write(ctx context.Context, key string, data []byte) error
	// upload copies what is new or changed in a folder.
	upload(ctx context.Context, dir, key string) error
	keys(ctx context.Context) (map[string]string, error)
}

// amazon uses the aws command with the role of the runner's task.
type amazon struct{ bucket, secret string }

func (amazon) name() string { return "aws" }

func (a amazon) url(key string) string { return "s3://" + a.bucket + "/" + key }

func (a amazon) read(ctx context.Context, key string) ([]byte, error) {
	return tool(ctx, nil, "aws", "s3", "cp", a.url(key), "-", "--only-show-errors")
}

func (a amazon) write(ctx context.Context, key string, data []byte) error {
	_, err := tool(ctx, data, "aws", "s3", "cp", "-", a.url(key), "--only-show-errors")
	return err
}

func (a amazon) upload(ctx context.Context, dir, key string) error {
	_, err := tool(ctx, nil, "aws", "s3", "sync", dir, a.url(key), "--only-show-errors", "--no-follow-symlinks")
	return err
}

func (a amazon) keys(ctx context.Context) (map[string]string, error) {
	out, err := tool(ctx, nil, "aws", "secretsmanager", "get-secret-value", "--secret-id", a.secret, "--query", "SecretString", "--output", "text")
	if err != nil {
		return nil, err
	}
	return parseKeys(out)
}

// parseKeys never repeats what it read, because that is secret.
func parseKeys(data []byte) (map[string]string, error) {
	keys := map[string]string{}
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, fmt.Errorf("the stored keys are not a JSON object of names and texts")
	}
	for name, value := range keys {
		if keys[name] = strings.TrimSpace(value); keys[name] == "" {
			delete(keys, name)
		}
	}
	return keys, nil
}

// tool runs a program. Its error has what the program wrote to its standard
// error and never its output, which can be a secret.
func tool(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(input), &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args[:min(2, len(args))], " "), err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}
