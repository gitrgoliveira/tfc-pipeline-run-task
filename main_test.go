package main

import "testing"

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
