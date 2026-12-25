package rehearsal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	logLines = "5000" // per container, from the end
	keepRuns = 10
)

var runFolder = regexp.MustCompile(`^[0-9a-f]{12}$`)

// logRoot is where logs go: a folder that only this user can read.
func logRoot() (string, error) {
	if state := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
		return filepath.Join(state, "dressrehearsal"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("there is no home folder to put them in")
	}
	return filepath.Join(home, ".local", "state", "dressrehearsal"), nil
}

// saveLogs writes what the copy's containers printed, without the secrets this
// program knows about. It returns the folder, or nothing if there were no
// containers.
func (r *rehearsal) saveLogs(ctx context.Context) (string, error) {
	all, err := r.containers(ctx)
	if err != nil || len(all) == 0 {
		return "", err
	}
	root, err := logRoot()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, r.run.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	slices.SortFunc(all, func(a, b container) int { return strings.Compare(a.Name, b.Name) })
	seen := map[string]int{}
	for _, c := range all {
		// Each kind of output comes separately, so put them back in order.
		stdout, stderr, err := r.d.Run(ctx, "logs", "--timestamps", "--tail", logLines, c.ID)
		if err != nil {
			return "", fmt.Errorf("Docker couldn't read the logs of %s", c.service())
		}
		text := r.redactor.Log(merge(string(stdout), string(stderr)) + epilogue(c))
		seen[c.service()]++
		name := c.service()
		if n := seen[name]; n > 1 {
			name = fmt.Sprintf("%s-%d", name, n)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".log"), []byte(text), 0o600); err != nil {
			return "", err
		}
	}
	prune(root)
	return dir, nil
}

// merge puts lines in the order of the times that they start with. Docker writes
// those at a fixed width, so they sort as text.
func merge(outputs ...string) string {
	var lines []string
	for _, o := range outputs {
		for line := range strings.Lines(o) {
			lines = append(lines, strings.TrimSuffix(line, "\n")+"\n")
		}
	}
	stamp := func(line string) string { s, _, _ := strings.Cut(line, " "); return s }
	slices.SortStableFunc(lines, func(a, b string) int { return strings.Compare(stamp(a), stamp(b)) })
	return strings.Join(lines, "")
}

// epilogue adds what Docker knows about how the container ended up.
func epilogue(c container) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n--- Container: %s, exit code %d, %d restarts\n", c.State.Status, c.State.ExitCode, c.RestartCount)
	if c.State.Error != "" {
		fmt.Fprintf(&b, "--- Docker: %s\n", c.State.Error)
	}
	if h := c.State.Health; h != nil && len(h.Log) > 0 {
		last := h.Log[len(h.Log)-1]
		fmt.Fprintf(&b, "--- Last health check: exit code %d\n%s\n", last.ExitCode, strings.TrimSpace(last.Output))
	}
	return b.String()
}

// prune removes the oldest logs, since even cleaned ones may hold private data.
func prune(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type run struct {
		path string
		at   time.Time
	}
	var runs []run
	for _, e := range entries {
		if info, err := e.Info(); err == nil && e.IsDir() && runFolder.MatchString(e.Name()) {
			runs = append(runs, run{filepath.Join(root, e.Name()), info.ModTime()})
		}
	}
	slices.SortFunc(runs, func(a, b run) int { return b.at.Compare(a.at) })
	for _, r := range runs[min(len(runs), keepRuns):] {
		os.RemoveAll(r.path)
	}
}
