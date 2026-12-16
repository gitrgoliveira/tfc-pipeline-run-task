package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	rt "tfc-pipeline-run-task/runTask"
)

func TestRunCommandTimeout(t *testing.T) {
	prevTimeout, prevWaitDelay := commandTimeout, commandWaitDelay
	t.Cleanup(func() {
		commandTimeout, commandWaitDelay = prevTimeout, prevWaitDelay
	})
	commandTimeout = 500 * time.Millisecond
	commandWaitDelay = 100 * time.Millisecond

	t.Run("direct", func(t *testing.T) {
		start := time.Now()
		res, err := runCommand(t.TempDir(), "sleep 5")
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("runCommand took %s, want prompt timeout", elapsed)
		}
		if err != nil {
			t.Fatalf("runCommand error = %v, want nil", err)
		}
		if res == nil || res.ExitCode != -1 {
			t.Fatalf("result = %+v, want ExitCode -1", res)
		}
		for _, want := range []string{"did not finish within", commandTimeout.String()} {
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
		res, err := runCommand(dir, "sh slow.sh")
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("runCommand took %s, want prompt timeout", elapsed)
		}
		if err != nil {
			t.Fatalf("runCommand error = %v, want nil", err)
		}
		if res == nil || res.ExitCode != -1 {
			t.Fatalf("result = %+v, want ExitCode -1", res)
		}
		for _, want := range []string{"did not finish within", commandTimeout.String()} {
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
	prevTimeout, prevWaitDelay := commandTimeout, commandWaitDelay
	t.Cleanup(func() {
		commandTimeout, commandWaitDelay = prevTimeout, prevWaitDelay
	})
	commandTimeout = 2 * time.Second
	commandWaitDelay = 100 * time.Millisecond

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bg.sh"), []byte("echo ok\nsleep 5 &\necho $! > child.pid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := runCommand(dir, "sh bg.sh")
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
	prevTimeout, prevWaitDelay := commandTimeout, commandWaitDelay
	t.Cleanup(func() {
		commandTimeout, commandWaitDelay = prevTimeout, prevWaitDelay
	})
	commandTimeout = 2 * time.Second
	commandWaitDelay = 100 * time.Millisecond

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fail.sh"), []byte("sleep 5 &\necho $! > child.pid\nexit 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := runCommand(dir, "sh fail.sh")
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

func TestRunCommandsReportsTimeoutAsError(t *testing.T) {
	prevTimeout, prevWaitDelay := commandTimeout, commandWaitDelay
	t.Cleanup(func() {
		commandTimeout, commandWaitDelay = prevTimeout, prevWaitDelay
	})
	commandTimeout = 100 * time.Millisecond
	commandWaitDelay = 100 * time.Millisecond

	script := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(script, []byte("sleep 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	outcomes, err := RunCommands(t.TempDir(), script, rt.RunTaskPayload{})
	if err != nil {
		t.Fatalf("RunCommands error = %v, want nil", err)
	}
	if len(outcomes) != 1 {
		t.Fatalf("outcomes = %d, want 1", len(outcomes))
	}
	if len(outcomes[0].Attributes.Tags.Status) != 1 || outcomes[0].Attributes.Tags.Status[0].Level != "error" {
		t.Fatalf("status tags = %+v, want single error level", outcomes[0].Attributes.Tags.Status)
	}
	if !strings.Contains(outcomes[0].Attributes.Body, "did not finish within") {
		t.Errorf("outcome body = %q, want it to contain did not finish within", outcomes[0].Attributes.Body)
	}
}

func TestRunCommandsSkipsBlankLines(t *testing.T) {
	script := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(script, []byte("\n  \t\ntrue\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	outcomes, err := RunCommands(t.TempDir(), script, rt.RunTaskPayload{})
	if err != nil {
		t.Fatalf("RunCommands error = %v, want nil", err)
	}
	if len(outcomes) != 1 || outcomes[0].Attributes.Description != "Command: true" {
		t.Fatalf("outcomes = %+v, want only the true command", outcomes)
	}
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
