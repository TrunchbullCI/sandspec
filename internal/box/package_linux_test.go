package box

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

func TestInstallFromRelease(t *testing.T) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	tw := tar.NewWriter(z)
	_ = tw.WriteHeader(&tar.Header{Name: "tool/run", Mode: 0o755, Size: 2})
	_, _ = tw.Write([]byte("ok"))
	tw.Close()
	z.Close()
	sum := sha256.Sum256(b.Bytes())
	good := hex.EncodeToString(sum[:])
	mux := http.NewServeMux()
	mux.HandleFunc("/tool.tar.gz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b.Bytes()) })
	for name, text := range map[string]string{
		"/good": strings.Repeat("0", 64) + "  other.tar.gz\n" + good + "  tool.tar.gz\n", "/bad": strings.Repeat("0", 64) + "  tool.tar.gz\n", "/none": good + "  other.tar.gz\n",
	} {
		mux.HandleFunc(name, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(text)) })
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	install := func(sums, lock string) (string, map[string]string, error) {
		into, records := filepath.Join(t.TempDir(), "tool"), map[string]string{}
		err := installPackage(&wire.Package{Name: "tool", Version: "1.0.0", URL: server.URL + "/tool.tar.gz", Sums: server.URL + sums, Strip: "tool/", Into: into, Record: "r", Integrity: lock}, records)
		return into, records, err
	}
	into, records, err := install("/good", "")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(into, "run")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("%v, %v", info, err)
	}
	if _, _, err := install("/good", records["r"]); err != nil {
		t.Errorf("with its own lock: %v", err)
	}
	for _, c := range [][3]string{
		{"/bad", "", "the download has"}, {"/none", "", "does not list"}, {"/good", "sha256-x", "the lock file has"},
	} {
		into, _, err := install(c[0], c[1])
		if err == nil || !strings.Contains(err.Error(), c[2]) {
			t.Errorf("%s %s: %v", c[0], c[1], err)
		}
		if _, err := os.Stat(into); err == nil {
			t.Errorf("%s %s: something was installed", c[0], c[1])
		}
	}
}
