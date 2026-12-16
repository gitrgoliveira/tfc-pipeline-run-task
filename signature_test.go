package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func sign(key, body string) string {
	mac := hmac.New(sha512.New, []byte(key))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

func postTestRequest(t *testing.T, key, body, signature string) *httptest.ResponseRecorder {
	t.Helper()
	data, err := os.ReadFile("scripts/pre_plan.sh")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	sum := hex.EncodeToString(digest[:])

	t.Setenv(hmacKeyEnv, key)
	req := httptest.NewRequest(http.MethodPost, "/scripts/pre_plan.sh?shasum=sha256:"+sum, strings.NewReader(body))
	req.Header.Set(signatureHeader, signature)
	res := httptest.NewRecorder()
	LocalHandleRequest(res, req)
	return res
}

func TestRequestSignature(t *testing.T) {
	good := `{"stage":"test","run_id":"run-abc"}`
	for name, tc := range map[string]struct {
		key, signature string
		want           int
	}{
		"signed":     {"k", sign("k", good), http.StatusOK},
		"unsigned":   {"k", "", http.StatusUnauthorized},
		"wrong key":  {"k", sign("other", good), http.StatusUnauthorized},
		"no key set": {"", sign("", good), http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			res := postTestRequest(t, tc.key, good, tc.signature)
			if res.Code != tc.want {
				t.Errorf("status = %d, want %d: %s", res.Code, tc.want, res.Body)
			}
			if tc.want == http.StatusUnauthorized {
				for _, want := range []string{signatureHeader, hmacKeyEnv} {
					if !strings.Contains(res.Body.String(), want) {
						t.Errorf("401 body = %q, want it to contain %s", res.Body.String(), want)
					}
				}
			}
		})
	}
}

func TestRequestBodyLimit(t *testing.T) {
	res := postTestRequest(t, "k", strings.Repeat("a", maxBodyBytes+1), "")
	if res.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want %d before the signature is checked: %s", res.Code, http.StatusRequestEntityTooLarge, res.Body)
	}
}

func TestRequestNames(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"valid":            {`{"stage":"test","run_id":"run-abc"}`, http.StatusOK},
		"run id traversal": {`{"stage":"test","run_id":"../../home"}`, http.StatusBadRequest},
		"bad stage":        {`{"stage":"../evil","run_id":"run-abc"}`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			res := postTestRequest(t, "k", tc.body, sign("k", tc.body))
			if res.Code != tc.want {
				t.Errorf("status = %d, want %d: %s", res.Code, tc.want, res.Body)
			}
			if tc.want == http.StatusBadRequest && !strings.Contains(res.Body.String(), "letters, digits, _ and -") {
				t.Errorf("400 body = %q, want it to name the allowed characters", res.Body.String())
			}
		})
	}
}
