package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	rt "tfc-pipeline-run-task/runTask"
)

// commandWaitDelay is how long a command's output may stay open after it exits
// or is stopped. A variable so tests can lower it.
var commandWaitDelay = 5 * time.Second

// maxOutputBytes is how much of each command's output is kept: its end, where the
// errors are. TFC rejects an outcome body over 5 MB.
const maxOutputBytes = 1 << 20

// tailBuffer keeps the last maxOutputBytes written to it.
type tailBuffer struct {
	data      []byte
	truncated bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	if extra := len(b.data) - maxOutputBytes; extra > 0 {
		b.data = b.data[extra:]
		b.truncated = true
	}
	return len(p), nil
}

// Bytes returns the kept output, saying so at the top if the start was dropped.
func (b *tailBuffer) Bytes() []byte {
	if !b.truncated {
		return b.data
	}
	return append([]byte("[earlier output truncated]\n"), b.data...)
}

type CommandResult struct {
	Output   string
	ExitCode int
}

// RunCommands runs each line of the script in turn. ctx limits all of them
// together: once it is done, the lines left are reported as errors, not run.
func RunCommands(ctx context.Context, workspace string, commandsFilePath string, runTaskPayload rt.RunTaskPayload) ([]rt.RunTaskOutcome, error) {

	outcomes := []rt.RunTaskOutcome{}

	// Read the commands from the file
	commands, err := readCommands(commandsFilePath)
	if err != nil {
		return nil, err
	}

	// Run each command
	for index, command := range commands {
		level := "none"
		outcome := rt.RunTaskOutcome{}
		outcome.Type = "task-result-outcomes"
		outcome.Attributes.OutcomeID = fmt.Sprintf("COMMAND-%d", index)
		result, err := runCommand(ctx, workspace, command)
		if err != nil {
			log.Println("Error executing command:", err)
			outcome.Attributes.Description = fmt.Sprintf("Error executing command: %s", err)
			level = "error"

			outcome.Attributes.Tags.Status = []rt.RunTaskRichLabel{
				{
					Label: "Status",
					Level: level,
				},
			}

		}
		if result != nil {

			outcome.Attributes.Description = fmt.Sprintf("Command: %s", command)
			outcome.Attributes.Body = result.Output

			if result.ExitCode == 0 {
				level = "info"
			} else {
				level = "error"
			}

			outcome.Attributes.Tags.Status = []rt.RunTaskRichLabel{
				{
					Label: "Status",
					Level: level,
				},
			}

			// For debugging
			// log.Println("Output:", result.Output)
			// log.Println("Exit Code:", result.ExitCode)
		}
		outcomes = append(outcomes, outcome)

	}
	return outcomes, nil
}

func runCommand(ctx context.Context, workingDirectory string, command string) (*CommandResult, error) {
	parts := strings.Fields(command)
	head := parts[0]
	parts = parts[1:]

	cmd := exec.CommandContext(ctx, head, parts...)
	cmd.Dir = workingDirectory
	cmd.WaitDelay = commandWaitDelay
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Kill the whole process group when ctx expires, not only the group leader.
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// The same writer for both, so their writes never run at the same time
	combined := &tailBuffer{}
	cmd.Stdout = combined
	cmd.Stderr = combined
	err := cmd.Run()
	output := combined.Bytes()

	// A command that failed or left a child holding its output without hitting a
	// deadline may still have processes running: kill its whole process group.
	// Process is nil when the command could not start.
	if err != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	exitCode := 0
	// ErrWaitDelay means the command exited 0 but a child kept its output open
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if ctx.Err() != nil {
			var message string
			if errors.Is(ctx.Err(), context.Canceled) {
				message = fmt.Sprintf("Stopped: %q, the run task server is shutting down", command)
				if cmd.Process == nil {
					message = fmt.Sprintf("Not run: %q, the run task server is shutting down", command)
				}
			} else {
				message = fmt.Sprintf("Stopped: %q was still running at the job's time limit of %s", command, jobTimeout)
				if cmd.Process == nil {
					message = fmt.Sprintf("Not run: %q, the job's time limit of %s had passed", command, jobTimeout)
				}
			}
			log.Println(message)
			output = append(output, "\n"+message...)
			exitCode = -1 // RunCommands reports this as an error
		} else if exitError, ok := err.(*exec.ExitError); ok {
			exitCode = exitError.ExitCode()
		} else {
			return nil, err
		}
	}

	return &CommandResult{
		Output:   string(output),
		ExitCode: exitCode,
	}, nil
}

func readCommands(filePath string) ([]string, error) {
	commands := []string{}

	// Open the file
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	// Read the file line by line
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		command := scanner.Text()
		trimmed := strings.TrimSpace(command)
		// Blank lines and comment lines (including a shebang) are not commands
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		commands = append(commands, command)
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return commands, nil
}

func FileMatchesSHA256(filePath string, expectedSHA256 string) (bool, error) {
	// Read the file
	data, err := os.ReadFile(filePath)
	if err != nil {
		return false, err
	}

	// Calculate the SHA-256 checksum
	hash := sha256.Sum256(data)
	calculatedSHA256 := hex.EncodeToString(hash[:])

	// Compare the calculated checksum with the expected one
	return calculatedSHA256 == expectedSHA256, nil
}
