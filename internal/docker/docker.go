// Package docker runs the docker command-line tool. Going through the CLI means
// contexts, registry logins and Compose behave exactly as they do for the user.
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Runner runs a docker command and returns what it printed.
type Runner interface {
	Run(ctx context.Context, args ...string) (stdout, stderr []byte, err error)
	// RunInput is Run with something to read on standard input.
	RunInput(ctx context.Context, stdin io.Reader, args ...string) (stdout, stderr []byte, err error)
}

// ErrNotInstalled means there is no docker command on this machine.
var ErrNotInstalled = errors.New("the docker command was not found")

const commandTimeout = 2 * time.Minute

// CLI is the real docker command.
type CLI struct{}

// Run implements Runner. The error never includes the command's output, because
// Compose can quote parts of a file that hold secrets. Callers that know a
// command is safe to quote can use Reason.
func (c CLI) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	return c.RunInput(ctx, nil, args...)
}

// RunInput implements Runner.
func (CLI) RunInput(ctx context.Context, stdin io.Reader, args ...string) ([]byte, []byte, error) {
	// Some commands take as long as their work does, such as copying data.
	if !slices.Contains([]string{"run", "pull", "compose"}, args[0]) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, commandTimeout)
		defer cancel()
	}

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
	// Ctrl+C in a terminal goes to a whole process group. Keeping docker out of
	// ours means a second Ctrl+C can't kill the commands that are cleaning up.
	// If this program is killed, a long download must not carry on without it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	// The system watches the thread that starts the command, so keep it around.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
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

// Error describes a failed command, using its own message where it gave one.
// Only use it for commands that never see the user's configuration.
func Error(what string, err error, stderr []byte) error {
	if errors.Is(err, ErrNotInstalled) || len(bytes.TrimSpace(stderr)) == 0 {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: %s", what, Reason(stderr))
}
