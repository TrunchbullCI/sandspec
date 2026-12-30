package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

var remoteRE = regexp.MustCompile("^(?:https://(?:[^/@]+@)?github\\.com/|git@github\\.com:|ssh://git@github\\.com/)([^/]+/[^/]+?)(?:\\.git)?/?$")

// locate fills in which commit of which repository this folder is. The runner
// gets the source from GitHub, so everything has to be there.
func locate(ctx context.Context, j *cloudjob.Job) error {
	git := func(args ...string) (string, error) {
		out, err := tool(ctx, nil, "git", args...)
		return strings.TrimSpace(string(out)), err
	}
	top, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	here, err := os.Getwd()
	if err != nil {
		return err
	}
	if here, err = filepath.EvalSymlinks(here); err != nil {
		return err
	}
	if top, err = filepath.EvalSymlinks(top); err != nil {
		return err
	}
	dir, err := filepath.Rel(top, here)
	if err != nil {
		return err
	}
	j.Directory = filepath.ToSlash(dir)
	if changed, err := git("status", "--porcelain"); err != nil {
		return err
	} else if changed != "" {
		return errors.New("there are changes that are not committed; the runner plays a commit, so commit and push them first")
	}
	if j.Commit, err = git("rev-parse", "HEAD"); err != nil {
		return err
	}
	// Any remote on GitHub that has the commit will do; origin goes first.
	names, err := git("remote")
	if err != nil {
		return err
	}
	remotes := append([]string{"origin"}, strings.Fields(names)...)
	for _, name := range remotes {
		url, err := git("remote", "get-url", name)
		m := remoteRE.FindStringSubmatch(url)
		if err != nil || m == nil {
			continue
		}
		if with, err := git("branch", "--remotes", "--list", name+"/*", "--contains", j.Commit); err == nil && with != "" {
			j.Repository = m[1]
			return nil
		}
	}
	return errors.New("this commit is not on GitHub yet; push it first")
}

// askSecret reads a value without showing it, or from a pipe.
func askSecret(in io.Reader, out io.Writer, name string) (string, error) {
	hidden := false
	if f, ok := in.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			hidden = true
			stty := func(arg string) error {
				cmd := exec.Command("stty", arg)
				cmd.Stdin = f
				return cmd.Run()
			}
			if err := stty("-echo"); err != nil {
				return "", fmt.Errorf("cannot hide what you type; pipe the value in: %w", err)
			}
			defer func() { _ = stty("echo") }()
			fmt.Fprintf(out, "%s (not shown): ", name)
		}
	}
	var value string
	var err error
	if hidden {
		value, err = readLine(in)
		fmt.Fprintln(out)
	} else {
		var data []byte
		data, err = io.ReadAll(io.LimitReader(in, 64<<10))
		value = strings.TrimSpace(string(data))
	}
	if err == nil && value == "" {
		err = errors.New("the value is empty")
	}
	return value, err
}

func readLine(in io.Reader) (string, error) {
	line, err := bufio.NewReader(in).ReadString('\n')
	if err == io.EOF && line != "" {
		err = nil
	}
	return strings.TrimSpace(line), err
}
