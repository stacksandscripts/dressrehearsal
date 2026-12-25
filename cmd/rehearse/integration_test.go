//go:build integration

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
)

// These tests use the real Docker on this machine and a throwaway registry, so
// that a new version can be published while a stack is running.

// The program copies and restarts itself, so the test binary has to be able to
// stand in for it.
func TestMain(m *testing.M) {
	if code, handled := sandbox.Internal(os.Args[1:], os.Stdin, os.Stdout); handled {
		os.Exit(code)
	}
	if os.Getenv("REHEARSE_TEST_MAIN") != "" {
		main()
	}
	os.Exit(m.Run())
}

const project = "dressrehearsal-test"

func dockerCmd(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("docker", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, &stderr)
	}
	return strings.TrimSpace(stdout.String())
}

// publish pushes a tiny image whose content is version, then forgets the tag.
func publish(t *testing.T, ref, version string) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "version"), version)
	write(t, filepath.Join(dir, "Dockerfile"), "FROM alpine:3\nCOPY version /version\nCMD [\"sleep\", \"300\"]\n")
	const tmp = "dressrehearsal-test-build"
	dockerCmd(t, "build", "--quiet", "--tag", tmp, dir)
	dockerCmd(t, "tag", tmp, ref+"-push")
	dockerCmd(t, "push", "--quiet", ref+"-push")
	dockerCmd(t, "buildx", "imagetools", "create", "--tag", ref, ref+"-push")
	dockerCmd(t, "rmi", tmp, ref+"-push")
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fingerprint captures everything on the host that a check must not change.
func fingerprint(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, args := range [][]string{
		{"ps", "--all", "--no-trunc", "--format", "{{.ID}} {{.Image}} {{.State}}"},
		{"images", "--all", "--no-trunc", "--digests", "--format", "{{.Repository}}:{{.Tag}} {{.Digest}} {{.ID}}"},
		{"network", "ls", "--no-trunc", "--quiet"},
		{"volume", "ls", "--quiet"},
	} {
		fmt.Fprintln(&b, dockerCmd(t, args...))
	}
	return b.String()
}

func rehearse(t *testing.T, arg string) (int, string) {
	t.Helper()
	before := fingerprint(t)
	var out bytes.Buffer
	code := run(t.Context(), docker.CLI{}, []string{arg}, &out, &out)
	if after := fingerprint(t); after != before {
		t.Errorf("rehearse %s changed the host\nbefore:\n%s\nafter:\n%s", arg, before, after)
	}
	if strings.Contains(out.String(), "hunter2") {
		t.Errorf("a secret was printed:\n%s", out.String())
	}
	return code, out.String()
}

func expect(t *testing.T, arg string, wantCode int, want ...string) {
	t.Helper()
	code, out := rehearse(t, arg)
	if code != wantCode {
		t.Errorf("rehearse %s: exit code %d, want %d\n%s", arg, code, wantCode, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("rehearse %s: output lacks %q\n%s", arg, w, out)
		}
	}
}

func TestAgainstRealStack(t *testing.T) {
	registry := dockerCmd(t, "run", "--detach", "--rm", "--publish", "127.0.0.1::5000", "registry:2")
	t.Cleanup(func() { dockerCmd(t, "rm", "--force", "--volumes", registry) })
	port := dockerCmd(t, "port", registry, "5000/tcp")
	ref := "localhost" + port[strings.LastIndex(port, ":"):] + "/app"

	file := filepath.Join(t.TempDir(), "compose.yml")
	compose := func(tag, extra string) {
		write(t, file, fmt.Sprintf(`
services:
  app:
    image: %s:%s
    init: true
    environment: {PASSWORD: hunter2}
    volumes: ["data:/data"]
%s
volumes: {data: {}}
`, ref, tag, extra))
	}
	up := func() { dockerCmd(t, "compose", "-p", project, "-f", file, "up", "--detach", "--quiet-pull") }

	publish(t, ref+":1", "one")
	compose("1", "")
	up()
	t.Cleanup(func() {
		dockerCmd(t, "compose", "-p", project, "down", "--volumes", "--rmi", "all", "--timeout", "0")
	})

	expect(t, project, exitSafe, "unchanged", "Nothing to update")
	expect(t, file, exitSafe, "Nothing to update")
	expect(t, "no-such-stack", exitCantTell, "no running stack")

	publish(t, ref+":1", "two")
	expect(t, project, exitCantTell, "sha256:", " -> ", "there is an update",
		"cut off from the network", "copied data", "cleaned up")

	for _, delay := range []time.Duration{0, 200 * time.Millisecond, 500 * time.Millisecond, 900 * time.Millisecond, 1800 * time.Millisecond} {
		interrupt(t, syscall.SIGINT, delay)
		interrupt(t, syscall.SIGKILL, delay)
	}

	publish(t, ref+":2", "three")
	compose("2", "")
	expect(t, project, exitCantTell, ref+":1 -> "+ref+":2")

	compose("2", "    labels: {a: b}\n  extra:\n    image: "+ref+":2\n")
	expect(t, project, exitCantTell, "new service")

	compose("1", "    privileged: true\n")
	expect(t, project, exitCantTell, "can't be rehearsed safely", "app: runs as privileged")

	// Data that can't be copied yet stops the run, and still leaves nothing behind.
	dockerCmd(t, "compose", "-p", project, "exec", "app", "touch", "/data/dump.rdb")
	compose("2", "")
	expect(t, project, exitCantTell, "holds a Redis database")

	compose("missing", "")
	expect(t, project, exitCantTell, "couldn't look up")

	write(t, file, "services: {app: {image: hunter2, nonsense: hunter2}}\n")
	expect(t, project, exitCantTell, "Compose can't read")
}

// interrupt runs rehearse as a separate process, sends it a signal once it has
// started creating things, and waits until everything it made is gone.
func interrupt(t *testing.T, sig syscall.Signal, delay time.Duration) {
	t.Helper()
	before := fingerprint(t)
	var out bytes.Buffer
	cmd := exec.Command("/proc/self/exe", project)
	cmd.Env = append(os.Environ(), "REHEARSE_TEST_MAIN=1")
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ours := func() string {
		return dockerCmd(t, "images", "--quiet", "--filter", "label=dressrehearsal.run") +
			dockerCmd(t, "network", "ls", "--quiet", "--filter", "label=dressrehearsal.run") +
			dockerCmd(t, "ps", "--all", "--quiet", "--filter", "label=dressrehearsal.run")
	}
	deadline := time.Now().Add(30 * time.Second)
	for ours() == "" {
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatalf("it never created anything:\n%s", &out)
		}
	}
	time.Sleep(delay)
	cmd.Process.Signal(sig)
	cmd.Wait()
	if sig != syscall.SIGKILL {
		// Later signals can arrive once it is already tidying up, which is fine.
		interrupted := delay > 0 || strings.Contains(out.String(), "interrupted")
		if cmd.ProcessState.ExitCode() != exitCantTell || !interrupted {
			t.Errorf("%v after %v: %v\n%s", sig, delay, cmd.ProcessState, &out)
		}
		if left := ours(); left != "" {
			t.Errorf("%v after %v: left %s", sig, delay, left)
		}
	}
	for ours() != "" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if after := fingerprint(t); after != before {
		t.Errorf("%v after %v left something behind\nbefore:\n%s\nafter:\n%s", sig, delay, before, after)
	}
}
