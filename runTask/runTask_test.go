package runTask

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeArchive(t *testing.T, name string, mode int64) string {
	t.Helper()
	return writeEntries(t, &tar.Header{Name: name, Mode: mode, Size: 1, Typeflag: tar.TypeReg})
}

// writeEntries writes a tar.gz with the given entries. Each regular file holds "x".
func writeEntries(t *testing.T, headers ...*tar.Header) string {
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
	for _, header := range headers {
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if _, err := tw.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func symlink(name, target string) *tar.Header {
	return &tar.Header{Name: name, Linkname: target, Typeflag: tar.TypeSymlink}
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

func TestExtractTarGzSymlinks(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "out")
	archive := writeEntries(t,
		symlink("env/prod/main.tf", "../../main.tf"), // comes before its target
		&tar.Header{Name: "main.tf", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		symlink("current", "env/prod/"),
		symlink("local.tf", "./main.tf"),
		symlink("here", "."),
	)
	if err := extractTarGz(archive, dest); err != nil {
		t.Fatalf("links inside the destination rejected: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "current", "main.tf")); err != nil || string(data) != "x" {
		t.Fatalf("chain of links read %q, %v", data, err)
	}
	for name, want := range map[string]string{
		"env/prod/main.tf": "../../main.tf",
		"current":          "env/prod/",
		"local.tf":         "./main.tf",
		"here":             ".",
	} {
		if target, err := os.Readlink(filepath.Join(dest, name)); err != nil || target != want {
			t.Fatalf("Readlink(%q) = %q, %v, want %q", name, target, err, want)
		}
	}
}

func TestExtractTarGzUnsafeSymlinks(t *testing.T) {
	for name, entries := range map[string][]*tar.Header{
		"empty target":                 {symlink("link", "")},
		"absolute target":              {symlink("link", "/etc/passwd")},
		"target above the destination": {symlink("dir/link", "../../outside")},
		"climbs out after a directory": {symlink("link", "dir/../../outside")},
		"parent after symlink to root": {symlink("here", "."), symlink("back", "here/..")},
		"parent after symlink to dir":  {symlink("current", "env/prod"), symlink("up", "current/..")},
		// "here/link" would sit in the destination itself, so ".." would leave it
		"link below another link": {symlink("here", "."), symlink("here/link", "../outside")},
	} {
		t.Run(name, func(t *testing.T) {
			if err := extractTarGz(writeEntries(t, entries...), filepath.Join(t.TempDir(), "out")); err == nil {
				t.Fatal("unsafe link was accepted")
			}
		})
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
	err := DownloadPlan(server.URL+"/signed-path?sig=signed-query", "token", planPath)
	assertStatusError(t, err, server.URL, "plan download", "404")
	if _, err := os.Stat(planPath); !os.IsNotExist(err) {
		t.Fatalf("plan file should not exist after 404 (stat err = %v)", err)
	}
}

func TestDownloadConfigVersionStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer server.Close()

	err := DownloadConfigVersion(server.URL+"/signed-path?sig=signed-query", "token", t.TempDir())
	assertStatusError(t, err, server.URL, "configuration download", "403")
}

func TestSendPatchRequestStatus(t *testing.T) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	wantBody := `{"errors":[{"detail":"invalid token"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, wantBody+strings.Repeat("x", maxErrorBodyBytes)+"tail-beyond-limit", http.StatusUnauthorized)
	}))
	defer server.Close()

	err := SendPatchRequest(server.URL+"/signed-path?sig=signed-query", []byte(`{}`), "token")
	assertStatusError(t, err, server.URL, "result report", "401")
	if !strings.Contains(logged.String(), wantBody) {
		t.Errorf("log = %q, want it to contain %q", logged.String(), wantBody)
	}
	if strings.Contains(logged.String(), "tail-beyond-limit") {
		t.Errorf("log was not limited to %d bytes of the response", maxErrorBodyBytes)
	}
}

// assertStatusError checks that err names the request, host and status, and
// nothing from the path or query of the URL, which can be signed.
func assertStatusError(t *testing.T, err error, serverURL, request, status string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s succeeded on status %s, want error", request, status)
	}
	for _, want := range []string{request, strings.TrimPrefix(serverURL, "http://"), status} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "signed") {
		t.Errorf("error = %q, must not contain the path or query", err)
	}
}

func TestTransportErrorsRedactSignedURL(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closed.Close()
	closedHost := strings.TrimPrefix(closed.URL, "http://")

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, closed.URL+"/redirect-secret?sig=redirect-query", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	calls := map[string]func(target string) error{
		"DownloadPlan": func(target string) error {
			return DownloadPlan(target, "token", filepath.Join(t.TempDir(), "plan.json"))
		},
		"SendPatchRequest": func(target string) error {
			return SendPatchRequest(target, []byte(`{}`), "token")
		},
	}

	for name, call := range calls {
		t.Run(name+"/closed", func(t *testing.T) {
			err := call(closed.URL + "/signed-path?sig=signed-query")
			if err == nil {
				t.Fatalf("%s to closed server succeeded, want error", name)
			}
			if !strings.Contains(err.Error(), closedHost) {
				t.Errorf("error = %q, want it to contain host %q", err, closedHost)
			}
			for _, secret := range []string{"signed-path", "signed-query"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error = %q, must not contain %q", err, secret)
				}
			}
			var opErr *net.OpError
			if !errors.As(err, &opErr) {
				t.Errorf("error = %q, want wrapped *net.OpError cause", err)
			}
		})

		t.Run(name+"/redirect", func(t *testing.T) {
			err := call(redirect.URL + "/signed-path?sig=signed-query")
			if err == nil {
				t.Fatalf("%s redirecting to closed server succeeded, want error", name)
			}
			if !strings.Contains(err.Error(), closedHost) {
				t.Errorf("error = %q, want it to contain host %q", err, closedHost)
			}
			for _, secret := range []string{"signed-path", "signed-query", "redirect-secret", "redirect-query"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error = %q, must not contain %q", err, secret)
				}
			}
			var opErr *net.OpError
			if !errors.As(err, &opErr) {
				t.Errorf("error = %q, want wrapped *net.OpError cause", err)
			}
		})

		t.Run(name+"/invalid-url", func(t *testing.T) {
			err := call(closed.URL + "/signed-path?sig=signed-query\n")
			if err == nil {
				t.Fatalf("%s with invalid URL succeeded, want error", name)
			}
			for _, secret := range []string{"signed-path", "signed-query"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error = %q, must not contain %q", err, secret)
				}
			}
		})
	}
}
