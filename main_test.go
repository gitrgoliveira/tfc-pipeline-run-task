package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rt "tfc-pipeline-run-task/runTask"
)

func TestIsScriptPath(t *testing.T) {
	for path, want := range map[string]bool{
		"./scripts/pre_plan.sh":    true,
		"./scripts/sub/x.sh":       true,
		"./main.go":                false,
		"./scripts":                false,
		"./scripts/../main.go":     false,
		"./scripts-evil/x.sh":      false,
		"./../scripts/pre_plan.sh": false,
		"/scripts/pre_plan.sh":     false,
		".":                        false,
	} {
		if got := isScriptPath(path); got != want {
			t.Errorf("isScriptPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestProcessJobCleansWorkspaceOnError(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	runID := fmt.Sprintf("run-cleanup-%d", time.Now().UnixNano())
	stage := "post_plan"
	pattern := filepath.Join(tmpDir, runID+"-*")

	var created []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The failure report is sent while the workspace still exists
		created, _ = filepath.Glob(pattern)
	}))
	defer server.Close()

	processJob(Job{
		Deadline: time.Now().Add(time.Minute),
		Payload: rt.RunTaskPayload{
			RunID:                 runID,
			Stage:                 stage,
			AccessToken:           "secret-token",
			PlanJsonAPIURL:        "http://127.0.0.1:1",
			TaskResultCallbackURL: server.URL,
		},
		Path: "scripts/pre_plan.sh",
	})

	if len(created) != 1 {
		t.Fatalf("workspaces seen by the failure report = %v, want 1", created)
	}

	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("workspace entries %v still exist after failed job", matches)
	}
}

func TestProcessJobWorkspaceIsPrivate(t *testing.T) {
	scriptDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	runID := fmt.Sprintf("run-private-%d", time.Now().UnixNano())
	pattern := filepath.Join(tmpDir, runID+"-post_plan-*")

	modes := map[string]os.FileMode{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The workspace is still there while the result is reported
		matches, _ := filepath.Glob(pattern)
		for _, workspace := range matches {
			for name, path := range map[string]string{"workspace": workspace, "payload.json": filepath.Join(workspace, "payload.json")} {
				if info, err := os.Stat(path); err == nil {
					modes[name] = info.Mode().Perm()
				}
			}
		}
	}))
	defer server.Close()

	script := filepath.Join(scriptDir, "script.sh")
	if err := os.WriteFile(script, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	processJob(Job{
		Deadline: time.Now().Add(time.Minute),
		Payload:  rt.RunTaskPayload{RunID: runID, Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script,
	})

	for name, want := range map[string]os.FileMode{"workspace": 0o700, "payload.json": 0o600} {
		if modes[name] != want {
			t.Errorf("%s mode = %04o, want %04o", name, modes[name], want)
		}
	}
}

func TestProcessJobIgnoresPredictablePath(t *testing.T) {
	scriptDir := t.TempDir()
	targetDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	runID := fmt.Sprintf("run-symlink-%d", time.Now().UnixNano())
	predictable := filepath.Join(tmpDir, runID+"-post_plan")
	if err := os.Symlink(targetDir, predictable); err != nil {
		t.Fatal(err)
	}

	var reported bool
	var targetEntries []os.DirEntry
	var readErr error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			reported = true
			targetEntries, readErr = os.ReadDir(targetDir)
		}
	}))
	defer server.Close()

	script := filepath.Join(scriptDir, "script.sh")
	if err := os.WriteFile(script, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	processJob(Job{
		Deadline: time.Now().Add(time.Minute),
		Payload:  rt.RunTaskPayload{RunID: runID, Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script,
	})

	if !reported {
		t.Fatal("job did not report result")
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(targetEntries) != 0 {
		t.Fatalf("symlink target directory was written to: %v", targetEntries)
	}
}

// A job that stops before it has results must still report back to TFC.
func TestProcessJobReportsFailures(t *testing.T) {
	// A configuration with a directory where the job writes payload.json
	var payloadDir bytes.Buffer
	gz := gzip.NewWriter(&payloadDir)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "payload.json", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()

	var report string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			report = string(body)
		case r.URL.Path == "/plan":
			http.NotFound(w, r)
		case r.URL.Path == "/config-payload-dir":
			w.Write(payloadDir.Bytes())
		default:
			io.WriteString(w, "not a tar.gz")
		}
	}))
	defer server.Close()

	for name, tc := range map[string]struct {
		configURL, planURL, script, want string
		blockWorkspace                   bool
	}{
		"workspace creation": {"", "", "scripts/pre_plan.sh", "Could not create the job workspace", true},
		"config download":    {server.URL + "/config", "", "scripts/pre_plan.sh", "Could not download the configuration", false},
		"payload write":      {server.URL + "/config-payload-dir", "", "scripts/pre_plan.sh", "Could not write the job payload", false},
		"plan download":      {"", server.URL + "/plan", "scripts/pre_plan.sh", "Could not download the plan", false},
		"unreadable script":  {"", "", "scripts/does_not_exist.sh", "Could not run the script", false},
	} {
		t.Run(name, func(t *testing.T) {
			report = ""
			runID := fmt.Sprintf("run-failure-%d", time.Now().UnixNano())
			tmpDir := t.TempDir()
			if tc.blockWorkspace {
				t.Setenv("TMPDIR", filepath.Join(tmpDir, "does-not-exist"))
			} else {
				t.Setenv("TMPDIR", tmpDir)
			}
			processJob(Job{
				Deadline: time.Now().Add(time.Minute),
				Payload: rt.RunTaskPayload{
					RunID:                           runID,
					Stage:                           "post_plan",
					ConfigurationVersionDownloadURL: tc.configURL,
					PlanJsonAPIURL:                  tc.planURL,
					TaskResultCallbackURL:           server.URL,
				},
				Path: tc.script,
			})

			for _, want := range []string{`"status":"failed"`, tc.want} {
				if !strings.Contains(report, want) {
					t.Errorf("callback received %q, want it to contain %s", report, want)
				}
			}
		})
	}
}

// The time limit starts when the request arrives, not when the job leaves the queue.
func TestHandlePayloadSetsJobDeadline(t *testing.T) {
	data, err := os.ReadFile("scripts/pre_plan.sh")
	if err != nil {
		t.Fatal(err)
	}

	before := time.Now()
	payload := rt.RunTaskPayload{RunID: "run-abc", Stage: "pre_plan"}
	if err := handlePayload(payload, "scripts/pre_plan.sh", fmt.Sprintf("sha256:%x", sha256.Sum256(data))); err != nil {
		t.Fatal(err)
	}

	job := <-jobQueue
	if job.Deadline.Before(before.Add(jobTimeout)) || job.Deadline.After(time.Now().Add(jobTimeout)) {
		t.Errorf("Deadline = %s, want %s after the request", job.Deadline, jobTimeout)
	}
}

// A job that waited past its deadline runs nothing, and still reports to TFC.
func TestProcessJobPastDeadline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())

	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(script, []byte("touch "+marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var report string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		report = string(body)
	}))
	defer server.Close()

	processJob(Job{
		Deadline: time.Now(),
		Payload:  rt.RunTaskPayload{RunID: "run-late", Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script,
	})

	for _, want := range []string{`"status":"failed"`, "Not run:"} {
		if !strings.Contains(report, want) {
			t.Errorf("callback received %q, want it to contain %s", report, want)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the script ran after the deadline (stat err = %v)", err)
	}
}

func TestProcessJobFailsOnNonZeroExit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())

	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(script, []byte("false\ntouch "+marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var report string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		report = string(body)
	}))
	defer server.Close()

	processJob(Job{
		Deadline: time.Now().Add(time.Minute),
		Payload:  rt.RunTaskPayload{RunID: "run-nonzero", Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script,
	})

	for _, want := range []string{`"status":"failed"`, "At least one command failed"} {
		if !strings.Contains(report, want) {
			t.Errorf("callback received %q, want it to contain %s", report, want)
		}
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the line after the failed command did not run: %v", err)
	}
}

func TestHandlePayloadInvalidShasum(t *testing.T) {
	payload := rt.RunTaskPayload{
		RunID: "run-abc",
		Stage: "test",
	}
	for name, shasum := range map[string]string{
		"missing":      "",
		"no colon":     "e72d4cbd289cae46769aa8302f9bb3f34858f60370175104bcfbe213bbadb468",
		"wrong prefix": "sha512:e72d4cbd289cae46769aa8302f9bb3f34858f60370175104bcfbe213bbadb468",
		"empty hash":   "sha256:",
	} {
		t.Run(name, func(t *testing.T) {
			err := handlePayload(payload, "scripts/pre_plan.sh", shasum)
			if err == nil {
				t.Fatalf("handlePayload with shasum %q succeeded, want error", shasum)
			}
			if !strings.Contains(err.Error(), "?shasum=sha256:") {
				t.Fatalf("handlePayload error = %q, want guidance containing ?shasum=sha256:", err.Error())
			}
		})
	}
}

func TestHandlePayloadDoesNotLogAccessToken(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	payload := rt.RunTaskPayload{RunID: "run-abc", Stage: "test", AccessToken: "secret-token"}
	// The payload is logged before any check, so a rejected request is enough
	if err := handlePayload(payload, "scripts/pre_plan.sh", ""); err == nil {
		t.Fatal("handlePayload without a shasum succeeded, want error")
	}

	if strings.Contains(logged.String(), payload.AccessToken) {
		t.Fatalf("log holds the access token: %s", logged.String())
	}
	if !strings.Contains(logged.String(), payload.RunID) {
		t.Fatalf("log does not name the run: %s", logged.String())
	}
}

func TestLocalHandleRequestQuotesLogNewlines(t *testing.T) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	t.Setenv(hmacKeyEnv, "k")
	body := `{"stage":"test","run_id":"run-abc"}`
	// A missing file, and a path below a file, which fails only when it is hashed
	for path, message := range map[string]string{
		"/scripts/x%0AFORGED_PATH_LINE":             "does not exist",
		"/scripts/pre_plan.sh/x%0AFORGED_PATH_LINE": "calculating hash",
	} {
		logged.Reset()
		req := httptest.NewRequest(http.MethodPost, path+"?shasum=sha256:abc%0AFORGED_SHASUM_LINE", strings.NewReader(body))
		req.Header.Set(signatureHeader, sign("k", body))
		res := httptest.NewRecorder()
		LocalHandleRequest(res, req)

		if res.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d: %s", res.Code, http.StatusBadRequest, res.Body)
		}

		out := logged.String()
		for _, forged := range []string{"\nFORGED_PATH_LINE", "\nFORGED_SHASUM_LINE"} {
			if strings.Contains(out, forged) {
				t.Errorf("log contains unescaped newline injection %q:\n%s", forged, out)
			}
		}
		for _, want := range []string{`\nFORGED_PATH_LINE`, `\nFORGED_SHASUM_LINE`, message} {
			if !strings.Contains(out, want) {
				t.Errorf("log does not contain expected escaped entry %q:\n%s", want, out)
			}
		}
	}
}

func TestProcessJobReportsFinalPatchFailure(t *testing.T) {
	scriptDir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())

	script := filepath.Join(scriptDir, "script.sh")
	if err := os.WriteFile(script, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			return
		}
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if len(bodies) == 1 {
			http.Error(w, "outcomes too large", http.StatusUnprocessableEntity)
		}
	}))
	defer server.Close()

	processJob(Job{
		Deadline: time.Now().Add(time.Minute),
		Payload: rt.RunTaskPayload{
			RunID:                 fmt.Sprintf("run-patch-fail-%d", time.Now().UnixNano()),
			Stage:                 "post_plan",
			TaskResultCallbackURL: server.URL,
		},
		Path: script,
	})

	if len(bodies) != 2 {
		t.Fatalf("PATCH requests = %d, want 2", len(bodies))
	}
	for _, want := range []string{`"status":"failed"`, "Could not report the task result"} {
		if !strings.Contains(bodies[1], want) {
			t.Errorf("second PATCH body = %q, want it to contain %s", bodies[1], want)
		}
	}
}

func TestNewServerTimeouts(t *testing.T) {
	server := newServer(":80")
	if server.Addr != ":80" {
		t.Errorf("Addr = %q, want :80", server.Addr)
	}
	if server.Handler != nil {
		t.Errorf("Handler = %v, want nil", server.Handler)
	}
	if server.ReadHeaderTimeout <= 0 || server.ReadTimeout <= 0 || server.IdleTimeout <= 0 {
		t.Errorf("timeouts = %s, %s, %s, want all set", server.ReadHeaderTimeout, server.ReadTimeout, server.IdleTimeout)
	}
}

func TestProcessJobDoesNotLogScriptOutput(t *testing.T) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	scriptDir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())

	script := filepath.Join(scriptDir, "script.sh")
	if err := os.WriteFile(script, []byte("echo secret-script-output\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()

	processJob(Job{
		Deadline: time.Now().Add(time.Minute),
		Payload: rt.RunTaskPayload{
			RunID:                 fmt.Sprintf("run-no-log-%d", time.Now().UnixNano()),
			Stage:                 "post_plan",
			TaskResultCallbackURL: server.URL,
		},
		Path: script,
	})

	if strings.Contains(logged.String(), "secret-script-output") {
		t.Fatalf("log contains script output: %s", logged.String())
	}
}
