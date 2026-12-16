package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestProcessJobReportsConfigDownloadFailure(t *testing.T) {
	var report string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			body, _ := io.ReadAll(r.Body)
			report = string(body)
			return
		}
		io.WriteString(w, "not a tar.gz")
	}))
	defer server.Close()

	processJob(Job{
		Payload: rt.RunTaskPayload{
			RunID:                           fmt.Sprintf("run-download-%d", time.Now().UnixNano()),
			Stage:                           "post_plan",
			ConfigurationVersionDownloadURL: server.URL,
			TaskResultCallbackURL:           server.URL,
		},
		Path: "scripts/pre_plan.sh",
	})

	for _, want := range []string{`"status":"failed"`, "Could not download the configuration"} {
		if !strings.Contains(report, want) {
			t.Errorf("callback received %q, want it to contain %s", report, want)
		}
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
