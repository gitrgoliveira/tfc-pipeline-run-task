package runTask

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func statusServer(t *testing.T, status int) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte("body"))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestDownloadPlanStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := DownloadPlan(statusServer(t, http.StatusUnauthorized), "token", path); err == nil {
		t.Fatal("a 401 response was accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("an error response was saved as the plan")
	}
	if err := DownloadPlan(statusServer(t, http.StatusOK), "token", path); err != nil {
		t.Fatal(err)
	}
}

func TestSendPatchRequestStatus(t *testing.T) {
	if err := SendPatchRequest(statusServer(t, http.StatusUnauthorized), []byte("{}"), "token"); err == nil {
		t.Fatal("a 401 response was reported as success")
	}
	if err := SendPatchRequest(statusServer(t, http.StatusOK), []byte("{}"), "token"); err != nil {
		t.Fatal(err)
	}
}
