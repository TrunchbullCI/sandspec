package box

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"golang.org/x/sys/unix"
)

const (
	imageCache = "/var/lib/simbox/images"
	maxImage   = 10 << 30 // unpacked bytes
)

type image struct {
	name   string // with the digest that was unpacked
	dir    string
	config v1.Config
}

// pull returns an unpacked image, downloading it from its registry only when
// it is not on this machine yet. A tag is resolved every time, with a HEAD
// request because Docker Hub limits the others; a digest never needs the
// network again.
func pull(ctx context.Context, cache, reference string) (*image, error) {
	ref, err := name.ParseReference(reference)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(cache, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return nil, err
	}

	options := []remote.Option{remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: runtime.GOARCH})}
	if _, ok := ref.(name.Tag); ok {
		if d, err := remote.Head(ref, options...); err == nil {
			ref = ref.Context().Digest(d.Digest.String())
		}
	}
	pinned := filepath.Join(cache, "ref-"+strings.ReplaceAll(ref.Identifier(), ":", "-"))
	if _, ok := ref.(name.Digest); ok {
		if target, err := os.Readlink(pinned); err == nil {
			if img, err := load(cache, ref, target); err == nil {
				return img, nil
			}
		}
	}
	img, err := remote.Image(ref, options...)
	if err != nil {
		return nil, err
	}
	digest, err := img.Digest()
	if err != nil {
		return nil, err
	}
	key := digest.Algorithm + "-" + digest.Hex
	if _, err := os.Stat(filepath.Join(cache, key)); err != nil {
		if err := unpack(img, cache, key); err != nil {
			return nil, fmt.Errorf("unpack: %w", err)
		}
	}
	if _, ok := ref.(name.Digest); ok {
		os.Remove(pinned)
		if err := os.Symlink(key, pinned); err != nil {
			return nil, err
		}
	}
	return load(cache, ref, key)
}

func load(cache string, ref name.Reference, key string) (*image, error) {
	dir := filepath.Join(cache, key)
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, err
	}
	img := &image{
		name: ref.Context().Name() + "@" + strings.Replace(key, "-", ":", 1),
		dir:  filepath.Join(dir, "rootfs"),
	}
	return img, json.Unmarshal(data, &img.config)
}

// unpack applies the layers to a temporary directory and renames it into
// place, so an interrupted pull is never used.
func unpack(img v1.Image, cache, key string) error {
	tmp, err := os.MkdirTemp(cache, "tmp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := errors.Join(os.Chmod(tmp, 0o755), os.Mkdir(filepath.Join(tmp, "rootfs"), 0o755)); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Join(tmp, "rootfs"))
	if err != nil {
		return err
	}
	defer root.Close()
	layers, err := img.Layers()
	if err != nil {
		return err
	}
	left := int64(maxImage)
	for _, layer := range layers {
		r, err := layer.Uncompressed()
		if err != nil {
			return err
		}
		err = applyLayer(root, r, &left)
		// Reading to the end checks the layer's digest.
		if _, copyErr := io.Copy(io.Discard, r); err == nil {
			err = copyErr
		}
		r.Close()
		if err != nil {
			return err
		}
	}
	config, err := img.ConfigFile()
	if err != nil {
		return err
	}
	data, err := json.Marshal(config.Config)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, "config.json"), data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(cache, key))
}

const (
	whiteout = ".wh."
	opaque   = ".wh..wh..opq"
)

// applyLayer writes one layer. os.Root keeps every operation inside the
// directory, whatever the names and links in the archive say. Device files,
// extended attributes, and the set-user-ID bits of files are dropped.
func applyLayer(root *os.Root, r io.Reader, left *int64) error {
	written := map[string]bool{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := applyEntry(root, tr, h, written, left); err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
	}
}

func applyEntry(root *os.Root, r io.Reader, h *tar.Header, written map[string]bool, left *int64) error {
	name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
	if name == "" {
		return nil
	}
	dir, base := path.Split(name)
	dir = path.Clean(dir)
	if base == opaque {
		return clearLower(root, dir, written)
	}
	if hidden, ok := strings.CutPrefix(base, whiteout); ok {
		return root.RemoveAll(path.Join(dir, hidden))
	}
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	old, err := root.Lstat(name)
	if err == nil && !(old.IsDir() && h.Typeflag == tar.TypeDir) {
		if err := root.RemoveAll(name); err != nil {
			return err
		}
	}
	mode := h.FileInfo().Mode()
	if h.Typeflag == tar.TypeDir {
		mode &= fs.ModePerm | fs.ModeSticky | fs.ModeSetgid
	} else {
		mode = mode.Perm()
	}
	switch h.Typeflag {
	case tar.TypeDir:
		if err := root.MkdirAll(name, 0o755); err != nil {
			return err
		}
	case tar.TypeReg:
		if *left -= h.Size; *left < 0 {
			return errors.New("the image is larger than 10 GiB")
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, r)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	case tar.TypeSymlink:
		if err := root.Symlink(h.Linkname, name); err != nil {
			return err
		}
	case tar.TypeLink:
		target := strings.TrimPrefix(path.Clean("/"+h.Linkname), "/")
		written[name] = true
		return root.Link(target, name)
	default:
		return nil
	}
	written[name] = true
	if err := root.Lchown(name, h.Uid, h.Gid); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeSymlink {
		return nil
	}
	return root.Chmod(name, mode)
}

// clearLower removes what earlier layers put in a directory.
func clearLower(root *os.Root, dir string, written map[string]bool) error {
	entries, err := fs.ReadDir(root.FS(), dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := path.Join(dir, e.Name())
		if written[name] {
			if e.IsDir() {
				if err := clearLower(root, name, written); err != nil {
					return err
				}
			}
			continue
		}
		if err := root.RemoveAll(name); err != nil {
			return err
		}
	}
	return nil
}
