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

func TestRequestSignatureAndNames(t *testing.T) {
	data, err := os.ReadFile("scripts/pre_plan.sh")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	sum := hex.EncodeToString(digest[:])
	good := `{"stage":"test","run_id":"run-abc"}`
	evil := `{"stage":"test","run_id":"../../home"}`

	for name, tc := range map[string]struct {
		key, body, signature string
		want                 int
	}{
		"signed":           {"k", good, sign("k", good), http.StatusOK},
		"unsigned":         {"k", good, "", http.StatusUnauthorized},
		"wrong key":        {"k", good, sign("other", good), http.StatusUnauthorized},
		"no key set":       {"", good, sign("", good), http.StatusUnauthorized},
		"run id traversal": {"k", evil, sign("k", evil), http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(hmacKeyEnv, tc.key)
			req := httptest.NewRequest(http.MethodPost, "/scripts/pre_plan.sh?shasum=sha256:"+sum, strings.NewReader(tc.body))
			req.Header.Set(signatureHeader, tc.signature)
			res := httptest.NewRecorder()
			LocalHandleRequest(res, req)
			if res.Code != tc.want {
				t.Errorf("status = %d, want %d: %s", res.Code, tc.want, res.Body)
			}
		})
	}
}
