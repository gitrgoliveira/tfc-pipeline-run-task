package runTask

import (
	"archive/tar"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestRequestsTimeOut(t *testing.T) {
	prev := httpClient.Timeout
	httpClient.Timeout = 50 * time.Millisecond
	defer func() { httpClient.Timeout = prev }()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release) // runs first: Close waits for the blocked handlers

	if err := DownloadPlan(server.URL, "token", filepath.Join(t.TempDir(), "plan.json")); err == nil {
		t.Error("DownloadPlan did not time out")
	}
	if err := DownloadConfigVersion(server.URL, "token", t.TempDir()); err == nil {
		t.Error("DownloadConfigVersion did not time out")
	}
	if err := SendPatchRequest(server.URL, []byte(`{}`), "token"); err == nil {
		t.Error("SendPatchRequest did not time out")
	}
}

func TestDownloadPlanStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()

	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := DownloadPlan(server.URL, "token", planPath); err == nil {
		t.Fatal("DownloadPlan succeeded on 404, want error")
	}
	if _, err := os.Stat(planPath); !os.IsNotExist(err) {
		t.Fatalf("plan file should not exist after 404 (stat err = %v)", err)
	}
}
