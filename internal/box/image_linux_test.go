package box

import (
	"archive/tar"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func file(name, data string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data)), PAXRecords: map[string]string{"TEST.data": data}}
}

func link(kind byte, name, target string) tar.Header {
	return tar.Header{Name: name, Typeflag: kind, Linkname: target, Mode: 0o777}
}

func layer(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range headers {
		data := h.PAXRecords["TEST.data"]
		h.PAXRecords = nil
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, data)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func apply(t *testing.T, dir string, layers ...[]byte) error {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	left := int64(1 << 20)
	for _, l := range layers {
		if err := applyLayer(root, bytes.NewReader(l), &left); err != nil {
			return err
		}
	}
	return nil
}

func TestLayers(t *testing.T) {
	dir := t.TempDir()
	setuid := file("bin/su", "x")
	setuid.Mode = 0o4755
	err := apply(t, dir,
		layer(t, file("a", "1"), file("gone", "1"), file("d/old", "1"), file("d/sub/old", "1"), setuid,
			link(tar.TypeSymlink, "lib", "usr/lib"), file("usr/lib/x", "1")),
		layer(t, file("a", "2"), file(".wh.gone", ""), file("d/new", "2"), file("d/.wh..wh..opq", ""),
			file("lib/y", "2"), link(tar.TypeLink, "hard", "usr/lib/x")),
	)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"a": "2", "gone": "", "d/old": "", "d/sub/old": "", "d/new": "2", "usr/lib/y": "2", "hard": "1",
	} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if string(got) != want || (err != nil) != (want == "") {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if info, err := os.Stat(filepath.Join(dir, "bin/su")); err != nil || info.Mode()&os.ModeSetuid != 0 {
		t.Errorf("set-user-ID was kept: %v, %v", info.Mode(), err)
	}
}

// Whatever an archive says, nothing outside the directory may change.
func TestLayersCannotEscape(t *testing.T) {
	for what, headers := range map[string][]tar.Header{
		"parent directory":  {file("../../escaped", "x")},
		"absolute link":     {link(tar.TypeSymlink, "out", "OUTSIDE"), file("out/escaped", "x")},
		"relative link":     {link(tar.TypeSymlink, "out", "../outside"), file("out/escaped", "x")},
		"hard link":         {link(tar.TypeLink, "copy", "../outside/secret")},
		"whiteout":          {file("../outside/.wh.secret", "")},
		"whiteout via link": {link(tar.TypeSymlink, "out", "OUTSIDE"), file("out/.wh.secret", "")},
	} {
		t.Run(what, func(t *testing.T) {
			base := t.TempDir()
			dir, outside := filepath.Join(base, "root"), filepath.Join(base, "outside")
			for _, d := range []string{dir, outside} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			for i := range headers {
				headers[i].Linkname = strings.Replace(headers[i].Linkname, "OUTSIDE", outside, 1)
			}
			err := apply(t, dir, layer(t, headers...))
			if data, readErr := os.ReadFile(filepath.Join(outside, "secret")); string(data) != "secret" {
				t.Errorf("the file outside changed: %q, %v", data, readErr)
			}
			for _, p := range []string{filepath.Join(outside, "escaped"), filepath.Join(base, "escaped")} {
				if _, err := os.Lstat(p); err == nil {
					t.Errorf("%s was written", p)
				}
			}
			if data, readErr := os.ReadFile(filepath.Join(dir, "copy")); readErr == nil {
				t.Errorf("linked to %q", data)
			}
			t.Log(err)
		})
	}
}

func TestPull(t *testing.T) {
	reg := registry.New()
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") {
			downloads.Add(1)
		}
		reg.ServeHTTP(w, r)
	}))
	data := layer(t, file("hello", "world"))
	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, l)
	if err != nil {
		t.Fatal(err)
	}
	img, err = mutate.Config(img, v1.Config{Env: []string{"A=b"}, WorkingDir: "/w"})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	repo := strings.TrimPrefix(server.URL, "http://") + "/test"
	tag, err := name.ParseReference(repo + ":latest")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	check := func(reference string) {
		t.Helper()
		got, err := pull(t.Context(), cache, reference)
		if err != nil {
			t.Fatal(err)
		}
		text, _ := os.ReadFile(filepath.Join(got.dir, "hello"))
		if string(text) != "world" || got.config.WorkingDir != "/w" || got.name != repo+"@"+digest.String() {
			t.Errorf("%s: file %q, image %+v", reference, text, got)
		}
	}
	check(repo + ":latest")
	first := downloads.Load()
	check(repo + ":latest")
	check(repo + "@" + digest.String())
	if n := downloads.Load(); n != first {
		t.Errorf("fetched %d manifests again", n-first)
	}
	server.Close()
	check(repo + "@" + digest.String())
	if _, err := pull(t.Context(), cache, repo+":latest"); err == nil {
		t.Error("a tag was used without asking the registry")
	}
}
