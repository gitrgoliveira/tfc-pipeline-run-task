package runTask

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeArchive(t *testing.T, name string, mode int64) string {
	t.Helper()
	return writeEntries(t, &tar.Header{Name: name, Mode: mode, Size: 1, Typeflag: tar.TypeReg})
}

// writeEntries writes a tar.gz with the given entries. Each regular file holds header.Size "x" bytes.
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
		if _, err := tw.Write(bytes.Repeat([]byte("x"), int(header.Size))); err != nil {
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
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, archive)
	}))
	defer server.Close()

	workspace := t.TempDir()
	if err := DownloadConfigVersion(context.Background(), server.URL, "token", workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "main.tf")); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadConfigVersionBadArchive(t *testing.T) {
	archive := writeArchive(t, "../escaped", 0o600)
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, archive)
	}))
	defer server.Close()

	if err := DownloadConfigVersion(context.Background(), server.URL, "token", t.TempDir()); err == nil {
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

func TestExtractTarGzOtherEntryTypes(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "out")
	archive := writeEntries(t,
		// GNU tar names its global header with an absolute path
		&tar.Header{Name: "/tmp/GlobalHead.1.1", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "c"}},
		&tar.Header{Name: "main.tf", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		&tar.Header{Name: "env/main.tf", Linkname: "./main.tf", Typeflag: tar.TypeLink},
		&tar.Header{Name: "sparse.tf", Mode: 0o600, Typeflag: tar.TypeGNUSparse, Format: tar.FormatGNU},
	)
	if err := extractTarGz(archive, dest); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "env", "main.tf")); err != nil || string(data) != "x" {
		t.Fatalf("hard link read %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "sparse.tf")); err != nil {
		t.Fatal(err)
	}
}

func TestExtractTarGzUnsafeHardLinks(t *testing.T) {
	for _, target := range []string{"", "/etc/passwd", "../outside"} {
		archive := writeEntries(t, &tar.Header{Name: "link", Linkname: target, Typeflag: tar.TypeLink})
		err := extractTarGz(archive, filepath.Join(t.TempDir(), "out"))
		if err == nil || !strings.Contains(err.Error(), "unsafe link") {
			t.Errorf("hard link to %q: error = %v, want unsafe link", target, err)
		}
	}
}

func TestRequestsTimeOut(t *testing.T) {
	prev := httpClient.Timeout
	httpClient.Timeout = 50 * time.Millisecond
	defer func() { httpClient.Timeout = prev }()

	release := make(chan struct{})
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release) // runs first: Close waits for the blocked handlers

	if err := DownloadPlan(context.Background(), server.URL, "token", filepath.Join(t.TempDir(), "plan.json")); err == nil {
		t.Error("DownloadPlan did not time out")
	}
	if err := DownloadConfigVersion(context.Background(), server.URL, "token", t.TempDir()); err == nil {
		t.Error("DownloadConfigVersion did not time out")
	}
	if err := SendPatchRequest(server.URL, []byte(`{}`), "token"); err == nil {
		t.Error("SendPatchRequest did not time out")
	}
}

// The job's deadline cuts off a download, and each report has its own limit.
func TestRequestDeadlines(t *testing.T) {
	prev := reportTimeout
	reportTimeout = 50 * time.Millisecond
	defer func() { reportTimeout = prev }()

	release := make(chan struct{})
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			// Headers arrive, the body does not
			w.(http.Flusher).Flush()
		}
		<-release
	}))
	defer server.Close()
	defer close(release) // runs first: Close waits for the blocked handlers

	start := time.Now()
	planCtx, cancelPlan := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelPlan()
	err := DownloadPlan(planCtx, server.URL, "token", filepath.Join(t.TempDir(), "plan.json"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("DownloadPlan error = %v, want deadline exceeded", err)
	}
	configCtx, cancelConfig := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelConfig()
	err = DownloadConfigVersion(configCtx, server.URL, "token", t.TempDir())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("DownloadConfigVersion error = %v, want deadline exceeded", err)
	}
	err = SendPatchRequest(server.URL, []byte(`{}`), "token")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("SendPatchRequest error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Errorf("requests took %s, want them cut off", elapsed)
	}
}

func TestDownloadPlanStatus(t *testing.T) {
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()

	planPath := filepath.Join(t.TempDir(), "plan.json")
	err := DownloadPlan(context.Background(), server.URL+"/signed-path?sig=signed-query", "token", planPath)
	assertStatusError(t, err, server.URL, "plan download", "404")
	if _, err := os.Stat(planPath); !os.IsNotExist(err) {
		t.Fatalf("plan file should not exist after 404 (stat err = %v)", err)
	}
}

func TestDownloadConfigVersionStatus(t *testing.T) {
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer server.Close()

	err := DownloadConfigVersion(context.Background(), server.URL+"/signed-path?sig=signed-query", "token", t.TempDir())
	assertStatusError(t, err, server.URL, "configuration download", "403")
}

func TestSendPatchRequestStatus(t *testing.T) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	wantBody := `{"errors":[{"detail":"invalid token"}]}`
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	for _, want := range []string{request, strings.TrimPrefix(serverURL, "https://"), status} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "signed") {
		t.Errorf("error = %q, must not contain the path or query", err)
	}
}

func TestTransportErrorsRedactSignedURL(t *testing.T) {
	closed := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closed.Close()
	closedHost := strings.TrimPrefix(closed.URL, "https://")

	redirect := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, closed.URL+"/redirect-secret?sig=redirect-query", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	redirectHost := strings.TrimPrefix(redirect.URL, "https://")

	calls := map[string]func(target string) error{
		"DownloadPlan": func(target string) error {
			return DownloadPlan(context.Background(), target, "token", filepath.Join(t.TempDir(), "plan.json"))
		},
		"SendPatchRequest": func(target string) error {
			return SendPatchRequest(target, []byte(`{}`), "token")
		},
	}

	for name, call := range calls {
		t.Run(name+"/closed", func(t *testing.T) {
			t.Setenv(HostEnv, closedHost)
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
			t.Setenv(HostEnv, redirectHost)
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
			t.Setenv(HostEnv, closedHost)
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

func TestDownloadConfigVersionSizeLimit(t *testing.T) {
	archive := writeArchive(t, "main.tf", 0o600)
	info, err := os.Stat(archive)
	if err != nil {
		t.Fatal(err)
	}

	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, archive)
	}))
	defer server.Close()

	prev := maxArchiveBytes
	t.Cleanup(func() { maxArchiveBytes = prev })

	maxArchiveBytes = info.Size()
	if err := DownloadConfigVersion(context.Background(), server.URL, "token", t.TempDir()); err != nil {
		t.Fatalf("archive at limit failed: %v", err)
	}

	maxArchiveBytes = info.Size() - 1
	workspace := t.TempDir()
	err = DownloadConfigVersion(context.Background(), server.URL, "token", workspace)
	if err == nil {
		t.Fatal("oversized archive was accepted")
	}
	if !strings.Contains(err.Error(), "download size") {
		t.Errorf("error = %q, want it to mention download size", err)
	}
	if _, statErr := os.Stat(filepath.Join(workspace, "main.tf")); !os.IsNotExist(statErr) {
		t.Fatalf("main.tf should not be extracted after download limit error (stat err = %v)", statErr)
	}
}

func TestExtractTarGzExtractedSizeLimit(t *testing.T) {
	prev := maxExtractedBytes
	t.Cleanup(func() { maxExtractedBytes = prev })
	maxExtractedBytes = 10

	t.Run("at limit", func(t *testing.T) {
		archive := writeEntries(t,
			&tar.Header{Name: "a.tf", Mode: 0o600, Size: 5, Typeflag: tar.TypeReg},
			&tar.Header{Name: "b.tf", Mode: 0o600, Size: 5, Typeflag: tar.TypeReg},
		)
		if err := extractTarGz(archive, t.TempDir()); err != nil {
			t.Fatalf("archive at extracted size limit failed: %v", err)
		}
	})

	t.Run("single file over limit", func(t *testing.T) {
		archive := writeEntries(t,
			&tar.Header{Name: "big.tf", Mode: 0o600, Size: 11, Typeflag: tar.TypeReg},
		)
		dest := t.TempDir()
		err := extractTarGz(archive, dest)
		if err == nil {
			t.Fatal("oversized file was accepted")
		}
		if !strings.Contains(err.Error(), "extracted size") {
			t.Errorf("error = %q, want it to mention extracted size", err)
		}
		if _, statErr := os.Stat(filepath.Join(dest, "big.tf")); !os.IsNotExist(statErr) {
			t.Fatalf("big.tf should not exist after extracted size error (stat err = %v)", statErr)
		}
	})

	t.Run("combined files over limit", func(t *testing.T) {
		archive := writeEntries(t,
			&tar.Header{Name: "a.tf", Mode: 0o600, Size: 6, Typeflag: tar.TypeReg},
			&tar.Header{Name: "b.tf", Mode: 0o600, Size: 6, Typeflag: tar.TypeReg},
		)
		dest := t.TempDir()
		err := extractTarGz(archive, dest)
		if err == nil {
			t.Fatal("combined files over limit were accepted")
		}
		if !strings.Contains(err.Error(), "extracted size") {
			t.Errorf("error = %q, want it to mention extracted size", err)
		}
		if _, statErr := os.Stat(filepath.Join(dest, "b.tf")); !os.IsNotExist(statErr) {
			t.Fatalf("b.tf should not exist after extracted size error (stat err = %v)", statErr)
		}
	})
}

func TestExtractTarGzEntryLimit(t *testing.T) {
	prev := maxArchiveEntries
	t.Cleanup(func() { maxArchiveEntries = prev })
	maxArchiveEntries = 2

	t.Run("at limit", func(t *testing.T) {
		archive := writeEntries(t,
			&tar.Header{Name: "a.tf", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
			&tar.Header{Name: "b.tf", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		)
		if err := extractTarGz(archive, t.TempDir()); err != nil {
			t.Fatalf("archive at entry limit failed: %v", err)
		}
	})

	t.Run("over limit", func(t *testing.T) {
		archive := writeEntries(t,
			&tar.Header{Name: "a.tf", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
			&tar.Header{Name: "dir", Mode: 0o700, Typeflag: tar.TypeDir},
			&tar.Header{Name: "c.tf", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		)
		err := extractTarGz(archive, t.TempDir())
		if err == nil {
			t.Fatal("archive over entry limit was accepted")
		}
		if !strings.Contains(err.Error(), "entry count") {
			t.Errorf("error = %q, want it to mention entry count", err)
		}
	})
}

// file is a regular entry. Its size tells the entries of one name apart.
func file(name string, mode, size int64) *tar.Header {
	return &tar.Header{Name: name, Mode: mode, Size: size, Typeflag: tar.TypeReg}
}

func hardLink(name, target string) *tar.Header {
	return &tar.Header{Name: name, Linkname: target, Typeflag: tar.TypeLink}
}

func assertSize(t *testing.T, path string, want int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || len(data) != want {
		t.Errorf("ReadFile(%q) = %q, %v, want %d bytes", path, data, err, want)
	}
}

func TestExtractTarGzFilePermissions(t *testing.T) {
	archive := writeEntries(t,
		file("ro.tf", 0o444, 1),
		file("ro.tf", 0o444, 2),
		file("noread.tf", 0o000, 3),
	)

	dest := filepath.Join(t.TempDir(), "out")
	if err := extractTarGz(archive, dest); err != nil {
		t.Fatalf("extractTarGz error = %v", err)
	}

	for name, size := range map[string]int{"ro.tf": 2, "noread.tf": 3} {
		path := filepath.Join(dest, name)
		assertSize(t, path, size)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o600 != 0o600 {
			t.Errorf("%s mode = %04o, want owner read and write", name, info.Mode().Perm())
		}
	}
}

func TestExtractTarGzHardLinkToSymlink(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "out")
	archive := writeEntries(t,
		symlink("a/sym", "../main.tf"),
		hardLink("b/hard", "a/sym"),
		file("main.tf", 0o600, 1),
	)
	if err := extractTarGz(archive, dest); err != nil {
		t.Fatalf("extractTarGz error = %v", err)
	}
	if target, err := os.Readlink(filepath.Join(dest, "b", "hard")); err != nil || target != "../main.tf" {
		t.Errorf("Readlink(b/hard) = %q, %v, want ../main.tf", target, err)
	}
	assertSize(t, filepath.Join(dest, "b", "hard"), 1)

	// The target stays inside from a/b, but not from the hard link's own directory
	archive = writeEntries(t,
		symlink("a/b/sym", "../../main.tf"),
		hardLink("top", "a/b/sym"),
	)
	err := extractTarGz(archive, filepath.Join(t.TempDir(), "out"))
	if err == nil || !strings.Contains(err.Error(), "unsafe link") {
		t.Errorf("error = %v, want unsafe link", err)
	}
}

// A later entry replaces an earlier one of the same name.
func TestExtractTarGzDuplicateEntries(t *testing.T) {
	archive := writeEntries(t,
		file("a.tf", 0o600, 1),
		file("b.tf", 0o600, 2),
		symlink("s", "a.tf"),
		symlink("s", "b.tf"),
		hardLink("h", "a.tf"),
		hardLink("h", "b.tf"),
		file("file-then-link", 0o600, 3),
		symlink("file-then-link", "a.tf"),
		symlink("link-then-file", "a.tf"),
		file("link-then-file", 0o600, 4),
		// Writing over a hard link must leave the file it was linked to alone
		hardLink("copy.tf", "a.tf"),
		file("copy.tf", 0o600, 5),
		// A hard link to itself changes nothing
		file("self.tf", 0o600, 6),
		hardLink("self.tf", "./self.tf"),
		symlink("selfsym", "a.tf"),
		hardLink("selfsym", "selfsym"),
	)

	dest := filepath.Join(t.TempDir(), "out")
	if err := extractTarGz(archive, dest); err != nil {
		t.Fatalf("extractTarGz error = %v", err)
	}

	for name, want := range map[string]string{"s": "b.tf", "file-then-link": "a.tf", "selfsym": "a.tf"} {
		if got, err := os.Readlink(filepath.Join(dest, name)); err != nil || got != want {
			t.Errorf("Readlink(%q) = %q, %v, want %q", name, got, err, want)
		}
	}
	if info, err := os.Lstat(filepath.Join(dest, "link-then-file")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("link-then-file Lstat = %v, %v, want a regular file", info, err)
	}
	for name, size := range map[string]int{"a.tf": 1, "h": 2, "link-then-file": 4, "copy.tf": 5, "self.tf": 6} {
		assertSize(t, filepath.Join(dest, name), size)
	}
}

func TestSendPatchRequestRetries(t *testing.T) {
	t.Run("retries 5xx and succeeds", func(t *testing.T) {
		prevDelay := reportRetryDelay
		reportRetryDelay = time.Millisecond
		defer func() { reportRetryDelay = prevDelay }()

		var attempts atomic.Int32
		var mu sync.Mutex
		var bodies []string
		server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
			switch n {
			case 1:
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			case 2:
				http.Error(w, "internal", http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer server.Close()

		wantPayload := `{"data":{"type":"task-results"}}`
		if err := SendPatchRequest(server.URL, []byte(wantPayload), "token"); err != nil {
			t.Fatalf("SendPatchRequest error = %v, want nil", err)
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
		mu.Lock()
		defer mu.Unlock()
		for i, body := range bodies {
			if body != wantPayload {
				t.Errorf("attempt %d body = %q, want %q", i, body, wantPayload)
			}
		}
	})

	t.Run("gives up after max attempts on 5xx", func(t *testing.T) {
		prevDelay := reportRetryDelay
		reportRetryDelay = time.Millisecond
		defer func() { reportRetryDelay = prevDelay }()

		var attempts atomic.Int32
		server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.Error(w, "bad gateway", http.StatusBadGateway)
		}))
		defer server.Close()

		err := SendPatchRequest(server.URL+"/signed-path?sig=signed-query", []byte(`{}`), "token")
		if got := attempts.Load(); got != reportAttempts {
			t.Fatalf("attempts = %d, want %d", got, reportAttempts)
		}
		assertStatusError(t, err, server.URL, "result report", "502")
	})

	t.Run("retries transport error and succeeds", func(t *testing.T) {
		prevDelay := reportRetryDelay
		reportRetryDelay = time.Millisecond
		defer func() { reportRetryDelay = prevDelay }()

		var attempts atomic.Int32
		server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				hj, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "no hijack", http.StatusInternalServerError)
					return
				}
				conn, _, err := hj.Hijack()
				if err == nil {
					conn.Close()
				}
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		if err := SendPatchRequest(server.URL, []byte(`{}`), "token"); err != nil {
			t.Fatalf("SendPatchRequest error = %v, want nil", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("does not retry 4xx or other non-5xx", func(t *testing.T) {
		prevDelay := reportRetryDelay
		reportRetryDelay = time.Millisecond
		defer func() { reportRetryDelay = prevDelay }()

		for _, code := range []int{http.StatusBadRequest, http.StatusNoContent} {
			var attempts atomic.Int32
			server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(code)
			}))
			err := SendPatchRequest(server.URL, []byte(`{}`), "token")
			server.Close()
			if err == nil {
				t.Fatalf("status %d succeeded, want error", code)
			}
			if got := attempts.Load(); got != 1 {
				t.Errorf("status %d attempts = %d, want 1", code, got)
			}
		}
	})

	t.Run("overall timeout caps retries and pauses", func(t *testing.T) {
		prevTimeout := reportTimeout
		prevDelay := reportRetryDelay
		reportTimeout = 50 * time.Millisecond
		reportRetryDelay = 500 * time.Millisecond
		defer func() {
			reportTimeout = prevTimeout
			reportRetryDelay = prevDelay
		}()

		var attempts atomic.Int32
		server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer server.Close()

		start := time.Now()
		err := SendPatchRequest(server.URL+"/signed-path?sig=signed-query", []byte(`{}`), "token")
		if elapsed := time.Since(start); elapsed >= 400*time.Millisecond {
			t.Errorf("SendPatchRequest took %s, want cap at reportTimeout", elapsed)
		}
		if got := attempts.Load(); got != 1 {
			t.Errorf("attempts = %d, want 1", got)
		}
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("error = %v, want the last answer, 503", err)
		}
		if strings.Contains(err.Error(), "signed") {
			t.Errorf("error = %q, must not contain path or query", err)
		}
	})
}

// newTestServer starts a TLS test server, trusts its certificate for the
// default HTTP transport and makes it the one host the service may call.
func newTestServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	prev := http.DefaultTransport
	http.DefaultTransport = s.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = prev })
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(HostEnv, u.Host)
	return s
}

func TestCheckURL(t *testing.T) {
	cases := map[string]struct {
		host, url string
		ok        bool
	}{
		"empty":            {"", "", true},
		"default host":     {"", "https://app.terraform.io/api/v2/runs/run-1/plan", true},
		"host case":        {"", "https://APP.terraform.io/x", true},
		"other host":       {"", "https://example.com/x", false},
		"look-alike host":  {"", "https://app.terraform.io.example.com/x", false},
		"user info":        {"", "https://app.terraform.io@example.com/x", false},
		"plain http":       {"", "http://app.terraform.io/x", false},
		"no scheme":        {"", "app.terraform.io/x", false},
		"enterprise host":  {"tfe.example.com", "https://tfe.example.com/x", true},
		"default when set": {"tfe.example.com", "https://app.terraform.io/x", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv(HostEnv, tc.host)
			err := CheckURL("field", tc.url)
			if (err == nil) != tc.ok {
				t.Fatalf("CheckURL(%q) = %v, want ok=%v", tc.url, err, tc.ok)
			}
			if err != nil && strings.Contains(err.Error(), tc.url) {
				t.Errorf("error repeats the URL: %v", err)
			}
		})
	}
}

func TestCallsRefuseOtherHosts(t *testing.T) {
	var calls atomic.Int32
	server := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	// The service may call app.terraform.io only; the test server is another host
	t.Setenv(HostEnv, "")

	if err := DownloadPlan(context.Background(), server.URL, "token", filepath.Join(t.TempDir(), "plan.json")); err == nil {
		t.Error("DownloadPlan called another host")
	}
	if err := DownloadConfigVersion(context.Background(), server.URL, "token", t.TempDir()); err == nil {
		t.Error("DownloadConfigVersion called another host")
	}
	if err := SendPatchRequest(server.URL, []byte(`{}`), "token"); err == nil {
		t.Error("SendPatchRequest called another host")
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("the other host received %d requests, want 0", n)
	}
}

func TestResolveURLKeepsPathAndQuery(t *testing.T) {
	t.Setenv(HostEnv, "")
	got, err := ResolveURL("field", "https://app.terraform.io/api/v2/runs/run-1/plan?sig=a%2Fb&x=1#frag")
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://app.terraform.io/api/v2/runs/run-1/plan?sig=a%2Fb&x=1"; got != want {
		t.Errorf("ResolveURL = %q, want %q", got, want)
	}
}
