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

// Jobs run one at a time, so a command that never exits would block every later
// one. Variables so tests can lower them.
var (
	commandTimeout   = 10 * time.Minute
	commandWaitDelay = 5 * time.Second
)

type CommandResult struct {
	Output   string
	ExitCode int
}

func RunCommands(workspace string, commandsFilePath string, runTaskPayload rt.RunTaskPayload) ([]rt.RunTaskOutcome, error) {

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
		result, err := runCommand(workspace, command)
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
			} else if result.ExitCode > 0 {
				level = "warning"
			} else if result.ExitCode < 0 {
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

func runCommand(workingDirectory string, command string) (*CommandResult, error) {
	parts := strings.Fields(command)
	head := parts[0]
	parts = parts[1:]

	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, head, parts...)
	cmd.Dir = workingDirectory
	cmd.WaitDelay = commandWaitDelay
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output, err := cmd.CombinedOutput()

	// A command that timed out, failed or left a child holding its output may
	// still have processes running: kill its whole process group. Process is nil
	// when the command could not start.
	if err != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	exitCode := 0
	// ErrWaitDelay means the command exited 0 but a child kept its output open
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		if ctx.Err() != nil {
			message := fmt.Sprintf("Stopped: %q did not finish within %s", command, commandTimeout)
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
		// A blank line is not a command
		if command := scanner.Text(); strings.TrimSpace(command) != "" {
			commands = append(commands, command)
		}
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
