package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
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
	runID := fmt.Sprintf("run-cleanup-%d", time.Now().UnixNano())
	stage := "post_plan"
	workspace := fmt.Sprintf("/tmp/%s-%s", runID, stage)
	t.Cleanup(func() { os.RemoveAll(workspace) })

	processJob(Job{
		Payload: rt.RunTaskPayload{
			RunID:          runID,
			Stage:          stage,
			AccessToken:    "secret-token",
			PlanJsonAPIURL: "http://127.0.0.1:1",
		},
		Path: "scripts/pre_plan.sh",
	})

	if _, err := os.Stat(workspace); !os.IsNotExist(err) {
		t.Fatalf("workspace %s still exists after failed job (stat err = %v)", workspace, err)
	}
}

func TestProcessJobWorkspaceIsPrivate(t *testing.T) {
	runID := fmt.Sprintf("run-private-%d", time.Now().UnixNano())
	workspace := fmt.Sprintf("/tmp/%s-post_plan", runID)
	payloadFile := filepath.Join(workspace, "payload.json")

	modes := map[string]os.FileMode{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The workspace is still there while the result is reported
		for _, path := range []string{workspace, payloadFile} {
			if info, err := os.Stat(path); err == nil {
				modes[path] = info.Mode().Perm()
			}
		}
	}))
	defer server.Close()

	script := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(script, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	processJob(Job{
		Payload: rt.RunTaskPayload{RunID: runID, Stage: "post_plan", TaskResultCallbackURL: server.URL},
		Path:    script,
	})

	for path, want := range map[string]os.FileMode{workspace: 0o700, payloadFile: 0o600} {
		if modes[path] != want {
			t.Errorf("%s mode = %04o, want %04o", path, modes[path], want)
		}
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
			if tc.blockWorkspace {
				workspace := fmt.Sprintf("/tmp/%s-post_plan", runID)
				if err := os.WriteFile(workspace, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Remove(workspace) })
			}
			processJob(Job{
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
