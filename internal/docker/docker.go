// Package docker runs the docker command-line tool. Going through the CLI means
// contexts, registry logins and Compose behave exactly as they do for the user.
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Runner runs a docker command and returns what it printed.
type Runner interface {
	Run(ctx context.Context, args ...string) (stdout, stderr []byte, err error)
}

// ErrNotInstalled means there is no docker command on this machine.
var ErrNotInstalled = errors.New("the docker command was not found")

const commandTimeout = 2 * time.Minute

// CLI is the real docker command.
type CLI struct{}

// Run implements Runner. The error never includes the command's output, because
// Compose can quote parts of a file that hold secrets. Callers that know a
// command is safe to quote can use Reason.
func (CLI) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second

	err := cmd.Run()
	switch {
	case err == nil:
	case errors.Is(err, exec.ErrNotFound):
		err = ErrNotInstalled
	case ctx.Err() != nil:
		err = fmt.Errorf("docker %s: %w", args[0], ctx.Err())
	default:
		err = fmt.Errorf("docker %s: %w", args[0], err)
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

// Reason returns the last non-empty line of a command's error output.
func Reason(stderr []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	return strings.TrimPrefix(strings.TrimSpace(lines[len(lines)-1]), "ERROR: ")
}
