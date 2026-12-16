package runTask

import (
	"archive/tar"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func writeArchive(t *testing.T, name string, mode int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.tar.gz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDownloadConfigVersion(t *testing.T) {
	archive := writeArchive(t, "main.tf", 0o600)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, archive)
	}))
	defer server.Close()

	workspace := t.TempDir()
	if err := DownloadConfigVersion(server.URL, "token", workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "main.tf")); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadConfigVersionBadArchive(t *testing.T) {
	archive := writeArchive(t, "../escaped", 0o600)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, archive)
	}))
	defer server.Close()

	if err := DownloadConfigVersion(server.URL, "token", t.TempDir()); err == nil {
		t.Fatal("extraction failure was not returned")
	}
}

func TestExtractTarGz(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "out")
	if err := extractTarGz(writeArchive(t, "dir/ok.tf", 0o600), dest); err != nil {
		t.Fatalf("safe entry rejected: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "dir", "ok.tf")); err != nil {
		t.Fatal(err)
	}
	if err := extractTarGz(writeArchive(t, "../escaped", 0o600), dest); err == nil {
		t.Fatal("entry outside the destination was accepted")
	}
	if _, err := os.Stat(filepath.Join(dest, "..", "escaped")); !os.IsNotExist(err) {
		t.Fatal("file was written outside the destination")
	}
}

func TestExtractTarGzExecutable(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "out")
	if err := extractTarGz(writeArchive(t, "helper.sh", 0o755), dest); err != nil {
		t.Fatalf("extract failed: %v", err)
	}
	info, err := os.Stat(filepath.Join(dest, "helper.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("extracted file mode = %04o, want executable", info.Mode().Perm())
	}
}
