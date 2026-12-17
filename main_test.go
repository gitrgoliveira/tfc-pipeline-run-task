package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	pattern := filepath.Join(tmpDir, "job-*")

	var created []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The failure report is sent while the workspace still exists
		created, _ = filepath.Glob(pattern)
	}))
	defer server.Close()

	processJob(context.Background(), Job{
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
	pattern := filepath.Join(tmpDir, "job-*")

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
	processJob(context.Background(), Job{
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
	processJob(context.Background(), Job{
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
			processJob(context.Background(), Job{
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

// A job that waited past its deadline runs nothing, downloads nothing, and still reports to TFC.
func TestProcessJobPastDeadline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())

	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(script, []byte("touch "+marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var downloaded bool
	var report string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config" {
			downloaded = true
			http.Error(w, "unexpected download", http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(r.Body)
		report = string(body)
	}))
	defer server.Close()

	processJob(context.Background(), Job{
		Deadline: time.Now().Add(-time.Second),
		Payload: rt.RunTaskPayload{
			RunID:                           "run-late",
			Stage:                           "post_plan",
			ConfigurationVersionDownloadURL: server.URL + "/config",
			TaskResultCallbackURL:           server.URL,
		},
		Path: script,
	})

	if downloaded {
		t.Fatal("configuration download ran after the deadline passed")
	}
	for _, want := range []string{`"status":"failed"`, "waited in the queue", "queue a new run in TFC"} {
		if !strings.Contains(report, want) {
			t.Errorf("callback received %q, want it to contain %s", report, want)
		}
	}
	if strings.Contains(report, "Could not download the configuration") {
		t.Errorf("callback received %q, must not misreport as configuration download failure", report)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the script ran after the deadline (stat err = %v)", err)
	}
}

func TestProcessJobCanceledBeforeStart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())

	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(script, []byte("touch "+marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var downloaded bool
	var report string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config" {
			downloaded = true
			http.Error(w, "unexpected download", http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(r.Body)
		report = string(body)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	processJob(ctx, Job{
		Deadline: time.Now().Add(time.Minute),
		Payload: rt.RunTaskPayload{
			RunID:                           "run-canceled",
			Stage:                           "post_plan",
			ConfigurationVersionDownloadURL: server.URL + "/config",
			TaskResultCallbackURL:           server.URL,
		},
		Path: script,
	})

	if downloaded {
		t.Fatal("configuration download ran after context cancellation")
	}
	for _, want := range []string{`"status":"failed"`, "shutting down"} {
		if !strings.Contains(report, want) {
			t.Errorf("callback received %q, want it to contain %s", report, want)
		}
	}
	if strings.Contains(report, "Could not download the configuration") {
		t.Errorf("callback received %q, must not misreport as configuration download failure", report)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the script ran after cancellation (stat err = %v)", err)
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

	processJob(context.Background(), Job{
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

	processJob(context.Background(), Job{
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

	processJob(context.Background(), Job{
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

func drainJobQueue() {
	for {
		select {
		case <-jobQueue:
		default:
			return
		}
	}
}

func TestLocalHandleRequestQueueFull(t *testing.T) {
	drainJobQueue()
	t.Cleanup(drainJobQueue)

	for i := 0; i < cap(jobQueue); i++ {
		jobQueue <- Job{}
	}

	data, err := os.ReadFile("scripts/pre_plan.sh")
	if err != nil {
		t.Fatal(err)
	}
	shasum := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	if err := handlePayload(rt.RunTaskPayload{RunID: "run-full", Stage: "pre_plan"}, "scripts/pre_plan.sh", shasum); !errors.Is(err, errQueueFull) {
		t.Fatalf("handlePayload error = %v, want errQueueFull", err)
	}

	body := `{"stage":"pre_plan","run_id":"run-full"}`
	res := postTestRequest(t, "k", body, sign("k", body))
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d: %s", res.Code, http.StatusServiceUnavailable, res.Body)
	}
	if !strings.Contains(res.Body.String(), "queue a new run in TFC") {
		t.Errorf("503 body = %q, want next-step guidance", res.Body.String())
	}
}

func TestHasErrorTag(t *testing.T) {
	outcomeWithLevels := func(levels ...string) rt.RunTaskOutcome {
		var o rt.RunTaskOutcome
		for _, level := range levels {
			o.Attributes.Tags.Status = append(o.Attributes.Tags.Status, rt.RunTaskRichLabel{
				Label: "Status",
				Level: level,
			})
		}
		return o
	}

	if hasErrorTag(nil) {
		t.Error("hasErrorTag(nil) = true, want false")
	}
	if hasErrorTag([]rt.RunTaskOutcome{}) {
		t.Error("hasErrorTag(empty) = true, want false")
	}
	if hasErrorTag([]rt.RunTaskOutcome{{}, outcomeWithLevels("info", "warning")}) {
		t.Error("hasErrorTag(info/warning) = true, want false")
	}
	if !hasErrorTag([]rt.RunTaskOutcome{outcomeWithLevels("info"), outcomeWithLevels("info", "error")}) {
		t.Error("hasErrorTag(with error) = false, want true")
	}
}

func TestHandlePayloadHashErrors(t *testing.T) {
	t.Run("checksum mismatch", func(t *testing.T) {
		data, err := os.ReadFile("scripts/pre_plan.sh")
		if err != nil {
			t.Fatal(err)
		}
		actual := fmt.Sprintf("%x", sha256.Sum256(data))

		err = handlePayload(rt.RunTaskPayload{RunID: "run-abc", Stage: "test"}, "scripts/pre_plan.sh", "sha256:0000")
		if err == nil {
			t.Fatal("handlePayload succeeded on checksum mismatch, want error")
		}
		msg := err.Error()
		for _, want := range []string{"does not match the checksum", "?shasum=", "sha256:"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error = %q, want it to contain %q", msg, want)
			}
		}
		if strings.Contains(msg, actual) {
			t.Errorf("error = %q, must not reveal actual hash", msg)
		}
	})

	t.Run("unreadable path", func(t *testing.T) {
		err := handlePayload(rt.RunTaskPayload{RunID: "run-abc", Stage: "test"}, "scripts/pre_plan.sh/child", "sha256:abc")
		if err == nil {
			t.Fatal("handlePayload succeeded on unreadable path, want error")
		}
		msg := err.Error()
		for _, want := range []string{"calculating hash", "readable file"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error = %q, want it to contain %q", msg, want)
			}
		}
		if strings.Contains(msg, `"open `) {
			t.Errorf("error = %q, must not wrap error in Go quotes", msg)
		}
	})
}

func TestProcessJobsStopsOnCancel(t *testing.T) {
	lowerWaitDelay(t)
	drainJobQueue()
	t.Cleanup(drainJobQueue)

	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	scriptDir := t.TempDir()
	started := filepath.Join(scriptDir, "started")
	slow := filepath.Join(scriptDir, "slow.sh")
	if err := os.WriteFile(slow, []byte("touch "+started+"\nsleep 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script1 := filepath.Join(scriptDir, "script1.sh")
	if err := os.WriteFile(script1, []byte("sh "+slow+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secondRan := filepath.Join(scriptDir, "second-ran")
	script2 := filepath.Join(scriptDir, "script2.sh")
	if err := os.WriteFile(script2, []byte("touch "+secondRan+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var reports []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reports = append(reports, string(body))
		mu.Unlock()
	}))
	defer server.Close()

	runPrefix := fmt.Sprintf("run-stop-%d", time.Now().UnixNano())
	jobQueue <- Job{
		Deadline: time.Now().Add(time.Minute),
		Payload:  rt.RunTaskPayload{RunID: runPrefix + "-1", Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script1,
	}
	jobQueue <- Job{
		Deadline: time.Now().Add(time.Minute),
		Payload:  rt.RunTaskPayload{RunID: runPrefix + "-2", Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script2,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		processJobs(ctx)
	}()

	waitDeadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(waitDeadline) {
			cancel()
			t.Fatal("first job did not start in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("processJobs did not stop promptly on cancel")
	}

	mu.Lock()
	gotReports := append([]string(nil), reports...)
	mu.Unlock()

	if len(gotReports) != 1 {
		t.Fatalf("reports = %d, want 1 (second queued job must not run)", len(gotReports))
	}
	if !strings.Contains(gotReports[0], "shutting down") {
		t.Errorf("first report = %q, want shutting down message", gotReports[0])
	}
	if _, err := os.Stat(secondRan); !os.IsNotExist(err) {
		t.Errorf("second job ran after cancellation (stat err = %v)", err)
	}
	matches, err := filepath.Glob(filepath.Join(tmpDir, "job-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("workspace entries %v still exist after shutdown", matches)
	}
}

func TestReportQueuedJobs(t *testing.T) {
	drainJobQueue()
	t.Cleanup(drainJobQueue)

	t.Setenv("TMPDIR", t.TempDir())

	scriptDir := t.TempDir()
	marker1 := filepath.Join(scriptDir, "ran1")
	script1 := filepath.Join(scriptDir, "script1.sh")
	if err := os.WriteFile(script1, []byte("touch "+marker1+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker2 := filepath.Join(scriptDir, "ran2")
	script2 := filepath.Join(scriptDir, "script2.sh")
	if err := os.WriteFile(script2, []byte("touch "+marker2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var reports []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reports = append(reports, string(body))
		mu.Unlock()
	}))
	defer server.Close()

	runPrefix := fmt.Sprintf("run-queued-%d", time.Now().UnixNano())
	jobQueue <- Job{
		Deadline: time.Now().Add(time.Minute),
		Payload:  rt.RunTaskPayload{RunID: runPrefix + "-1", Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script1,
	}
	jobQueue <- Job{
		Deadline: time.Now().Add(time.Minute),
		Payload:  rt.RunTaskPayload{RunID: runPrefix + "-2", Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:     script2,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reportQueuedJobs(ctx)

	mu.Lock()
	gotReports := append([]string(nil), reports...)
	mu.Unlock()

	if len(gotReports) != 2 {
		t.Fatalf("reports = %d, want 2", len(gotReports))
	}
	for i, report := range gotReports {
		for _, want := range []string{`"status":"failed"`, "shutting down"} {
			if !strings.Contains(report, want) {
				t.Errorf("report %d = %q, want it to contain %s", i, report, want)
			}
		}
	}
	for _, marker := range []string{marker1, marker2} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Errorf("queued script ran after cancellation (%s stat err = %v)", marker, err)
		}
	}
	if len(jobQueue) != 0 {
		t.Errorf("jobQueue still holds %d jobs, want 0", len(jobQueue))
	}
}

func TestProcessJobReplacesConfigLinks(t *testing.T) {
	const (
		wantMainTF = "resource \"null_resource\" \"x\" {}\n"
		wantPlan   = "{\"format_version\":\"1.2\"}\n"
	)

	for _, tc := range []struct {
		name     string
		linkType byte
	}{
		{"symlink", tar.TypeSymlink},
		{"hardlink", tar.TypeLink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var archive bytes.Buffer
			gz := gzip.NewWriter(&archive)
			tw := tar.NewWriter(gz)
			if err := tw.WriteHeader(&tar.Header{
				Name:     "main.tf",
				Mode:     0o600,
				Size:     int64(len(wantMainTF)),
				Typeflag: tar.TypeReg,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(tw, wantMainTF); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"payload.json", "plan.json"} {
				if err := tw.WriteHeader(&tar.Header{
					Name:     name,
					Linkname: "main.tf",
					Typeflag: tc.linkType,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}

			var report string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPatch:
					body, _ := io.ReadAll(r.Body)
					report = string(body)
				case r.URL.Path == "/config":
					w.Write(archive.Bytes())
				case r.URL.Path == "/plan":
					io.WriteString(w, wantPlan)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			t.Setenv("TMPDIR", t.TempDir())
			outDir := t.TempDir()
			script := filepath.Join(t.TempDir(), "copy.sh")
			scriptBody := fmt.Sprintf(
				"cp main.tf %s\ncp payload.json %s\ncp plan.json %s\n",
				filepath.Join(outDir, "main.tf"),
				filepath.Join(outDir, "payload.json"),
				filepath.Join(outDir, "plan.json"),
			)
			if err := os.WriteFile(script, []byte(scriptBody), 0o600); err != nil {
				t.Fatal(err)
			}

			payload := rt.RunTaskPayload{
				RunID:                           fmt.Sprintf("run-links-%d", time.Now().UnixNano()),
				Stage:                           "post_plan",
				AccessToken:                     "secret-token",
				ConfigurationVersionDownloadURL: server.URL + "/config",
				PlanJsonAPIURL:                  server.URL + "/plan",
				TaskResultCallbackURL:           server.URL,
			}
			wantPayload, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}

			processJob(context.Background(), Job{
				Deadline: time.Now().Add(time.Minute),
				Payload:  payload,
				Path:     script,
			})

			if !strings.Contains(report, `"status":"passed"`) {
				t.Fatalf("report = %q, want passed", report)
			}
			for name, want := range map[string]string{
				"main.tf":      wantMainTF,
				"payload.json": string(wantPayload),
				"plan.json":    wantPlan,
			} {
				got, err := os.ReadFile(filepath.Join(outDir, name))
				if err != nil {
					t.Fatalf("ReadFile(%s): %v", name, err)
				}
				if string(got) != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestProcessJobDownloadInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name             string
		what             string
		isConfig         bool
		cancelOnDownload bool
		want             string
	}{
		{"config shutdown", "configuration", true, true, "shutting down"},
		{"config time limit", "configuration", true, false, "time limit"},
		{"plan shutdown", "plan", false, true, "shutting down"},
		{"plan time limit", "plan", false, false, "time limit"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			release := make(chan struct{})
			var mu sync.Mutex
			var report string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/download" {
					if tc.cancelOnDownload {
						cancel()
					}
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				report = string(body)
				mu.Unlock()
			}))
			defer server.Close()
			defer close(release) // runs first: Close waits for the blocked handlers

			payload := rt.RunTaskPayload{
				RunID:                 fmt.Sprintf("run-interrupt-%d", time.Now().UnixNano()),
				Stage:                 "post_plan",
				TaskResultCallbackURL: server.URL + "/callback",
			}
			if tc.isConfig {
				payload.ConfigurationVersionDownloadURL = server.URL + "/download"
			} else {
				payload.PlanJsonAPIURL = server.URL + "/download"
			}

			deadline := time.Now().Add(time.Minute)
			if !tc.cancelOnDownload {
				deadline = time.Now().Add(250 * time.Millisecond)
			}

			processJob(ctx, Job{
				Deadline: deadline,
				Payload:  payload,
				Path:     "scripts/pre_plan.sh",
			})

			mu.Lock()
			got := report
			mu.Unlock()

			for _, want := range []string{`"status":"failed"`, tc.want, tc.what + " download"} {
				if !strings.Contains(got, want) {
					t.Errorf("report = %q, want it to contain %q", got, want)
				}
			}
			if strings.Contains(got, "Could not download") {
				t.Errorf("report = %q, must not contain \"Could not download\"", got)
			}
		})
	}
}

func TestCheckTFCURL(t *testing.T) {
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
			t.Setenv(hostEnv, tc.host)
			err := checkTFCURL("field", tc.url)
			if (err == nil) != tc.ok {
				t.Fatalf("checkTFCURL(%q) = %v, want ok=%v", tc.url, err, tc.ok)
			}
			if err != nil && strings.Contains(err.Error(), tc.url) {
				t.Errorf("error repeats the URL: %v", err)
			}
		})
	}
}

func TestHandlePayloadRejectsOtherHosts(t *testing.T) {
	for field, payload := range map[string]rt.RunTaskPayload{
		"configuration_version_download_url": {RunID: "run-abc", Stage: "test", ConfigurationVersionDownloadURL: "https://example.com/x"},
		"plan_json_api_url":                  {RunID: "run-abc", Stage: "test", PlanJsonAPIURL: "https://example.com/x"},
		"task_result_callback_url":           {RunID: "run-abc", Stage: "test", TaskResultCallbackURL: "https://example.com/x"},
	} {
		err := handlePayload(payload, "scripts/pre_plan.sh", "sha256:0000")
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("handlePayload with a bad %s = %v, want an error naming it", field, err)
		}
	}
}
