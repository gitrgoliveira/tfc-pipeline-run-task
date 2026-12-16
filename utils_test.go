package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	rt "tfc-pipeline-run-task/runTask"
)

// lowerWaitDelay shortens commandWaitDelay for one test.
func lowerWaitDelay(t *testing.T) {
	prev := commandWaitDelay
	t.Cleanup(func() { commandWaitDelay = prev })
	commandWaitDelay = 100 * time.Millisecond
}

// timeLimit is a context that ends after d.
func timeLimit(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// Keep the default commandWaitDelay (5s) so a timeout that leaves a child
// holding the output pipe open would stall past the 2s check below.
func TestRunCommandTimeout(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		start := time.Now()
		res, err := runCommand(timeLimit(t, 500*time.Millisecond), t.TempDir(), "sleep 5")
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("runCommand took %s, want prompt timeout", elapsed)
		}
		if err != nil {
			t.Fatalf("runCommand error = %v, want nil", err)
		}
		if res == nil || res.ExitCode != -1 {
			t.Fatalf("result = %+v, want ExitCode -1", res)
		}
		for _, want := range []string{"still running", jobTimeout.String()} {
			if !strings.Contains(res.Output, want) {
				t.Errorf("output = %q, want it to contain %q", res.Output, want)
			}
		}
	})

	t.Run("child keeps output pipe open", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "slow.sh"), []byte("sleep 5 &\necho $! > child.pid\nwait\necho done\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		res, err := runCommand(timeLimit(t, 500*time.Millisecond), dir, "sh slow.sh")
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("runCommand took %s, want prompt timeout", elapsed)
		}
		if err != nil {
			t.Fatalf("runCommand error = %v, want nil", err)
		}
		if res == nil || res.ExitCode != -1 {
			t.Fatalf("result = %+v, want ExitCode -1", res)
		}
		for _, want := range []string{"still running", jobTimeout.String()} {
			if !strings.Contains(res.Output, want) {
				t.Errorf("output = %q, want it to contain %q", res.Output, want)
			}
		}
		if strings.Contains(res.Output, "done") {
			t.Errorf("output = %q, must not contain done", res.Output)
		}
		waitForProcessGone(t, filepath.Join(dir, "child.pid"))
	})
}

func TestRunCommandWaitDelaySuccess(t *testing.T) {
	lowerWaitDelay(t)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bg.sh"), []byte("echo ok\nsleep 5 &\necho $! > child.pid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := runCommand(context.Background(), dir, "sh bg.sh")
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("runCommand took %s, want prompt return after WaitDelay", elapsed)
	}
	if err != nil {
		t.Fatalf("runCommand error = %v, want nil", err)
	}
	if res == nil || res.ExitCode != 0 {
		t.Fatalf("result = %+v, want ExitCode 0", res)
	}
	if !strings.Contains(res.Output, "ok") {
		t.Errorf("output = %q, want it to contain ok", res.Output)
	}
	waitForProcessGone(t, filepath.Join(dir, "child.pid"))
}

func TestRunCommandNonZeroExitKillsChild(t *testing.T) {
	lowerWaitDelay(t)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fail.sh"), []byte("sleep 5 &\necho $! > child.pid\nexit 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := runCommand(context.Background(), dir, "sh fail.sh")
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("runCommand took %s, want prompt return", elapsed)
	}
	if err != nil {
		t.Fatalf("runCommand error = %v, want nil", err)
	}
	if res == nil || res.ExitCode != 1 {
		t.Fatalf("result = %+v, want ExitCode 1", res)
	}
	waitForProcessGone(t, filepath.Join(dir, "child.pid"))
}

// One time limit covers the whole script, not each line.
func TestRunCommandsShareOneTimeLimit(t *testing.T) {
	lowerWaitDelay(t)

	script := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(script, []byte("sleep 5\nsleep 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	outcomes, err := RunCommands(timeLimit(t, 100*time.Millisecond), t.TempDir(), script, rt.RunTaskPayload{})
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("RunCommands took %s, want prompt timeout", elapsed)
	}
	if err != nil {
		t.Fatalf("RunCommands error = %v, want nil", err)
	}
	if len(outcomes) != 2 {
		t.Fatalf("outcomes = %d, want 2", len(outcomes))
	}
	for i, want := range []string{"Stopped:", "Not run:"} {
		if tags := outcomes[i].Attributes.Tags.Status; len(tags) != 1 || tags[0].Level != "error" {
			t.Errorf("line %d status tags = %+v, want single error level", i, tags)
		}
		if body := outcomes[i].Attributes.Body; !strings.Contains(body, want) {
			t.Errorf("line %d outcome body = %q, want it to contain %q", i, body, want)
		}
	}
}

func TestRunCommandsSkipsBlankLines(t *testing.T) {
	script := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(script, []byte("\n  \t\ntrue\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	outcomes, err := RunCommands(context.Background(), t.TempDir(), script, rt.RunTaskPayload{})
	if err != nil {
		t.Fatalf("RunCommands error = %v, want nil", err)
	}
	if len(outcomes) != 1 || outcomes[0].Attributes.Description != "Command: true" {
		t.Fatalf("outcomes = %+v, want only the true command", outcomes)
	}
}

// Only the end of a noisy command's output is kept, from stdout and stderr alike.
func TestRunCommandCapsOutput(t *testing.T) {
	dir := t.TempDir()
	noisy := fmt.Sprintf("echo FIRST-LINE\nhead -c %d /dev/zero\necho LAST-STDOUT\necho LAST-STDERR >&2\n", maxOutputBytes)
	if err := os.WriteFile(filepath.Join(dir, "noisy.sh"), []byte(noisy), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := runCommand(context.Background(), dir, "sh noisy.sh")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("runCommand = %+v, %v, want ExitCode 0", res, err)
	}
	kept, ok := strings.CutPrefix(res.Output, "[earlier output truncated]\n")
	if !ok {
		t.Fatalf("output starts %.60q, want the truncation marker", res.Output)
	}
	if len(kept) != maxOutputBytes {
		t.Errorf("kept %d bytes, want %d", len(kept), maxOutputBytes)
	}
	if strings.Contains(kept, "FIRST-LINE") || !strings.HasSuffix(kept, "LAST-STDOUT\nLAST-STDERR\n") {
		t.Errorf("kept the wrong end of the output")
	}
}

func TestRunCommandsSkipsComments(t *testing.T) {
	script := filepath.Join(t.TempDir(), "script.sh")
	content := "#!/bin/sh\n# top comment\n  # indented comment\ntrue\n# trailing comment\n"
	if err := os.WriteFile(script, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	outcomes, err := RunCommands(context.Background(), t.TempDir(), script, rt.RunTaskPayload{})
	if err != nil {
		t.Fatalf("RunCommands error = %v, want nil", err)
	}
	if len(outcomes) != 1 || outcomes[0].Attributes.Description != "Command: true" {
		t.Fatalf("outcomes = %+v, want only the true command", outcomes)
	}
	if tags := outcomes[0].Attributes.Tags.Status; len(tags) != 1 || tags[0].Level != "info" {
		t.Fatalf("status tags = %+v, want single info level", tags)
	}
}

func TestRunCommandsCanceled(t *testing.T) {
	lowerWaitDelay(t)

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	slow := "sleep 5 &\necho $! > child.pid.tmp\nmv child.pid.tmp child.pid\nwait\n"
	if err := os.WriteFile(filepath.Join(dir, "slow.sh"), []byte(slow), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(script, []byte("sh slow.sh\necho second\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(pidFile); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()

	start := time.Now()
	outcomes, err := RunCommands(ctx, dir, script, rt.RunTaskPayload{})
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("RunCommands took %s, want prompt cancellation", elapsed)
	}
	if err != nil {
		t.Fatalf("RunCommands error = %v, want nil", err)
	}
	if len(outcomes) != 2 {
		t.Fatalf("outcomes = %d, want 2", len(outcomes))
	}
	for i, wantPrefix := range []string{"Stopped:", "Not run:"} {
		if tags := outcomes[i].Attributes.Tags.Status; len(tags) != 1 || tags[0].Level != "error" {
			t.Errorf("line %d status tags = %+v, want single error level", i, tags)
		}
		body := outcomes[i].Attributes.Body
		if !strings.Contains(body, wantPrefix) || !strings.Contains(body, "shutting down") {
			t.Errorf("line %d body = %q, want %q and shutting down", i, body, wantPrefix)
		}
		if strings.Contains(body, "time limit") {
			t.Errorf("line %d body = %q, must not mention time limit", i, body)
		}
	}
	waitForProcessGone(t, pidFile)
}

func waitForProcessGone(t *testing.T, pidFile string) {
	t.Helper()

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("parse child pid %q: %v", string(data), err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d still alive after 2s (kill err = %v)", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
