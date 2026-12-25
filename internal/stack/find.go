// Package stack reads a running Compose stack, works out what an update would
// change, and says whether the stack can be rehearsed. It never changes anything.
package stack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Labels that Compose puts on every container it creates.
const (
	labelProject    = "com.docker.compose.project"
	labelService    = "com.docker.compose.service"
	labelOneOff     = "com.docker.compose.oneoff"
	labelConfigHash = "com.docker.compose.config-hash"
	labelFiles      = "com.docker.compose.project.config_files"
	labelWorkingDir = "com.docker.compose.project.working_dir"
	labelEnvFiles   = "com.docker.compose.project.environment_file"
)

// Container is a live container that belongs to the stack.
type Container struct {
	ID         string
	Service    string
	ImageID    string // the exact image it runs
	ImageRef   string // the name it was started with
	ConfigHash string
	Running    bool
	Mounts     []Mount

	env []string // holds secrets, so it isn't exported and must not be printed
}

// Getenv returns one of the container's environment variables. It may be secret.
func (c Container) Getenv(name string) string {
	for _, kv := range c.env {
		if k, v, _ := strings.Cut(kv, "="); k == name {
			return v
		}
	}
	return ""
}

// Mount is storage that a live container uses.
type Mount struct {
	Type        string // "bind", "volume" or "tmpfs"
	Name        string // of a volume
	Source      string // path on the host
	Destination string // path in the container
	RW          bool
}

// Project is a Compose project that is running on this host.
type Project struct {
	Name       string
	Files      []string
	WorkingDir string
	EnvFiles   []string
	Containers []Container
}

type inspected struct {
	ID     string `json:"Id"`
	Image  string
	State  struct{ Running bool }
	Mounts []Mount

	Config struct {
		Image  string
		Labels map[string]string
		Env    []string
	}
}

// Find locates the running project that arg names. arg is a project name, or a
// path to a Compose file if it contains a slash or ends in .yml or .yaml. A bare
// word is always a name, since the current directory often holds a folder with
// the same name as the stack.
func Find(ctx context.Context, d docker.Runner, arg string) (*Project, error) {
	if arg == "" {
		return nil, errors.New("the stack name is empty")
	}
	byPath := strings.Contains(arg, "/") || strings.HasSuffix(arg, ".yml") || strings.HasSuffix(arg, ".yaml")

	filter := "label=" + labelProject
	if !byPath {
		filter += "=" + arg
	}
	all, err := inspectAll(ctx, d, filter)
	if err != nil {
		return nil, err
	}

	name := arg
	if byPath {
		if name, err = projectUsing(all, arg); err != nil {
			return nil, err
		}
	}

	p := &Project{Name: name}
	running := false
	first := true
	for _, c := range all {
		l := c.Config.Labels
		if l[labelProject] != name || strings.EqualFold(l[labelOneOff], "true") {
			continue
		}
		files, env := splitList(l[labelFiles]), splitList(l[labelEnvFiles])
		if first {
			p.Files, p.EnvFiles, p.WorkingDir = files, env, l[labelWorkingDir]
			first = false
		} else if !slices.Equal(files, p.Files) || !slices.Equal(env, p.EnvFiles) || l[labelWorkingDir] != p.WorkingDir {
			return nil, fmt.Errorf("parts of %s were started from different Compose files, so it isn't clear which ones describe it", name)
		}
		running = running || c.State.Running
		p.Containers = append(p.Containers, Container{
			ID:         c.ID,
			Service:    l[labelService],
			ImageID:    c.Image,
			ImageRef:   c.Config.Image,
			ConfigHash: l[labelConfigHash],
			Running:    c.State.Running,
			Mounts:     c.Mounts,
			env:        c.Config.Env,
		})
	}
	if !running {
		return nil, fmt.Errorf("no running stack called %q (see: docker compose ls)", name)
	}
	if len(p.Files) == 0 || p.WorkingDir == "" {
		return nil, fmt.Errorf("Docker has no record of which Compose file started %s", name)
	}
	for _, f := range slices.Concat(p.Files, p.EnvFiles) {
		if _, err := os.Stat(f); err != nil {
			return nil, fmt.Errorf("%s was started from %s, which can't be read here", name, f)
		}
	}
	return p, nil
}

func inspectAll(ctx context.Context, d docker.Runner, filter string) ([]inspected, error) {
	out, stderr, err := d.Run(ctx, "ps", "--all", "--quiet", "--no-trunc", "--filter", filter)
	if err != nil {
		return nil, docker.Error("couldn't list containers", err, stderr)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	out, stderr, err = d.Run(ctx, append([]string{"container", "inspect"}, ids...)...)
	if err != nil {
		return nil, docker.Error("couldn't read the containers", err, stderr)
	}
	var all []inspected
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, errors.New("couldn't understand Docker's description of the containers")
	}
	return all, nil
}

// projectUsing returns the one project that was started from the file at path.
func projectUsing(all []inspected, path string) (string, error) {
	want, err := realPath(path)
	if err != nil {
		return "", fmt.Errorf("can't read %s", path)
	}
	if info, err := os.Stat(want); err != nil || info.IsDir() {
		return "", fmt.Errorf("%s is not a Compose file", path)
	}
	var names []string
	for _, c := range all {
		for _, f := range splitList(c.Config.Labels[labelFiles]) {
			if got, err := realPath(f); err == nil && got == want {
				names = append(names, c.Config.Labels[labelProject])
			}
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	switch len(names) {
	case 0:
		return "", fmt.Errorf("no running stack was started from %s", path)
	case 1:
		return names[0], nil
	}
	return "", fmt.Errorf("%s started more than one stack (%s); use a name instead", path, strings.Join(names, ", "))
}

func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}
