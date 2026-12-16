package main

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"regexp"
)

// hmacKeyEnv names the environment variable holding the run task HMAC key.
const hmacKeyEnv = "TFC_RUN_TASK_HMAC_KEY"

// signatureHeader carries the hex encoded HMAC-SHA512 of the request body.
const signatureHeader = "X-TFC-Task-Signature"

// safeName matches values that can be used as part of a directory name.
var safeName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// validSignature reports whether signature is the HMAC-SHA512 of body under key.
// An empty key never validates.
func validSignature(key, body []byte, signature string) bool {
	got, err := hex.DecodeString(signature)
	if err != nil || len(key) == 0 {
		return false
	}
	mac := hmac.New(sha512.New, key)
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}
