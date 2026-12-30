package sim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/TrunchbullCI/sandspec/sandbox"
)

const libraryModule = "github.com/TrunchbullCI/sandspec"

// source is which version of a program is running. What is not known is empty.
type source struct {
	library, module, pkg string
	fingerprint, commit  string
	modified             *bool
}

// readSource finds the source of this program. A wrong fingerprint would make
// different simulations look the same, so there is none in case of doubt.
func readSource(ctx context.Context, s *sandbox.Sandbox, note func(string)) source {
	src := source{library: "sandspec"}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		note("no fingerprint: the program does not say how it was built")
		return src
	}
	for _, m := range append(info.Deps, &info.Main) {
		if m.Path == libraryModule && m.Version != "" {
			src.library = "sandspec " + strings.Trim(m.Version, "()")
		}
	}
	if info.Path == "" || info.Path == "command-line-arguments" {
		note("no fingerprint: start the program with \"go run .\" and not with the names of its files")
		return src
	}
	src.module, src.pkg = info.Main.Path, info.Path
	if err := builtFromHere(ctx, info.Path); err != nil {
		reason, _, _ := strings.Cut(err.Error(), "\n")
		note("no fingerprint: " + reason)
		return src
	}
	lock, err := s.Lock()
	var files []string
	if err == nil {
		src.fingerprint, files, err = fingerprint(ctx, info.Path, lock)
	}
	if err != nil {
		note("no fingerprint: " + err.Error())
		return src
	}
	src.commit, src.modified = commit(ctx, files)
	return src
}

func command(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%s %s: %w: %s", name, args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, err
}

// builtFromHere makes sure that this program is the source in the current
// module and not an older version of it. "go run" has just compiled it.
// Otherwise the compiled package has to be the one in the program.
func builtFromHere(ctx context.Context, pkg string) error {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	cache, err := command(ctx, "go", "env", "GOCACHE")
	if err != nil {
		return err
	}
	if strings.Contains(filepath.ToSlash(program), "/go-build") || strings.HasPrefix(program, strings.TrimSpace(string(cache))+string(filepath.Separator)) {
		return nil
	}
	built, err := command(ctx, "go", "tool", "buildid", program)
	if err != nil {
		return err
	}
	now, err := command(ctx, "go", "list", "-export", "-f", "{{.BuildID}}", pkg)
	if err != nil {
		return err
	}
	// The parts of a program's ID are those of linking around those of its
	// main package, and the last one of a package is the hash of its content.
	a, b := strings.Split(strings.TrimSpace(string(built)), "/"), strings.Split(strings.TrimSpace(string(now)), "/")
	if len(a) != 4 || len(b) != 2 || a[2] != b[1] {
		return errors.New("the program was not built from the source in this folder, or with other flags; \"go run .\" always works")
	}
	return nil
}

// fingerprint hashes the source of a package and of everything it uses that
// go.sum does not pin, with go.mod, go.sum and the lock file. It returns the
// files too.
func fingerprint(ctx context.Context, pkg string, lock []byte) (string, []string, error) {
	kinds := []string{"GoFiles", "CgoFiles", "IgnoredGoFiles", "CFiles", "CXXFiles", "HFiles", "SFiles", "SysoFiles", "EmbedFiles", "IgnoredOtherFiles"}
	out, err := command(ctx, "go", "list", "-deps", "-json=ImportPath,Dir,Module,"+strings.Join(kinds, ","), pkg)
	if err != nil {
		return "", nil, err
	}
	names := map[string]string{} // by path on this computer
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var raw map[string]json.RawMessage
		if err := dec.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return "", nil, err
		}
		var p struct {
			ImportPath, Dir string
			Module          *struct {
				Path, GoMod string
				Main        bool
				Replace     *struct{ Version string }
			}
		}
		all, _ := json.Marshal(raw)
		if err := json.Unmarshal(all, &p); err != nil {
			return "", nil, err
		}
		if m := p.Module; m == nil || !m.Main && (m.Replace == nil || m.Replace.Version != "") {
			continue
		}
		for _, kind := range kinds {
			var files []string
			if len(raw[kind]) > 0 {
				if err := json.Unmarshal(raw[kind], &files); err != nil {
					return "", nil, err
				}
			}
			for _, f := range files {
				names[filepath.Join(p.Dir, f)] = path.Join(p.ImportPath, filepath.ToSlash(f))
			}
		}
		names[p.Module.GoMod] = p.Module.Path + " go.mod"
		if sum := filepath.Join(filepath.Dir(p.Module.GoMod), "go.sum"); p.Module.Main {
			if _, err := os.Stat(sum); err == nil {
				names[sum] = p.Module.Path + " go.sum"
			}
		}
	}
	if len(names) == 0 {
		return "", nil, fmt.Errorf("%s has no source here", pkg)
	}
	var lines, files []string
	for file, name := range names {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", nil, err
		}
		lines, files = append(lines, fmt.Sprintf("%x %q\n", sha256.Sum256(data), name)), append(files, file)
	}
	lines = append(lines, fmt.Sprintf("%x lock\n", sha256.Sum256(lock)))
	slices.Sort(lines)
	slices.Sort(files)
	sum := sha256.Sum256([]byte(strings.Join(lines, "")))
	return "sha256:" + hex.EncodeToString(sum[:]), files, nil
}

// commit returns the Git commit of the files, and whether they differ from it.
func commit(ctx context.Context, files []string) (string, *bool) {
	dir := filepath.Dir(files[0])
	head, err := command(ctx, "git", "-C", dir, "rev-parse", "HEAD")
	if err != nil {
		return "", nil
	}
	changed, err := command(ctx, "git", append([]string{"-C", dir, "status", "--porcelain", "--ignored", "--"}, files...)...)
	if err != nil {
		return strings.TrimSpace(string(head)), nil
	}
	modified := len(bytes.TrimSpace(changed)) > 0
	return strings.TrimSpace(string(head)), &modified
}
