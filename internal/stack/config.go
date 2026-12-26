package stack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Config is the stack's Compose configuration after Compose has resolved it. It
// contains secrets, so it must never be printed or written to disk.
type Config struct {
	Services  map[string]map[string]json.RawMessage
	TopLevel  []string          // top-level sections in use
	Networks  []string          // names used inside the file, such as "default"
	Volumes   map[string]string // Docker's name for each volume named in the file
	Secrets   json.RawMessage
	Configs   json.RawMessage
	Hashes    map[string]string // Compose's own fingerprint of each service's settings
	UnsetVars []string          // variables the file uses that have no value here
}

var unsetVar = regexp.MustCompile(`The \\?"([A-Za-z0-9_]+)\\?" variable is not set`)

// composeArgs starts a Compose command on the project's own files.
func (p *Project) composeArgs() []string {
	args := []string{"compose", "--project-name", p.Name, "--project-directory", p.WorkingDir}
	for _, f := range p.Files {
		args = append(args, "--file", f)
	}
	for _, f := range p.EnvFiles {
		args = append(args, "--env-file", f)
	}
	return args
}

// LoadConfig asks Compose to resolve the project's files as they are on disk now.
func LoadConfig(ctx context.Context, d docker.Runner, p *Project) (*Config, error) {
	base := p.composeArgs()
	// Running services can belong to a profile, and are left out without this.
	base = append(base, "--profile", "*", "config")

	out, stderr, err := d.Run(ctx, append(slices.Clone(base), "--format", "json")...)
	if err != nil {
		return nil, composeError(err, p)
	}
	var top map[string]json.RawMessage
	cfg := &Config{Hashes: map[string]string{}}
	// Decoding errors can quote the input, so they are replaced, not wrapped.
	if json.Unmarshal(out, &top) != nil || json.Unmarshal(top["services"], &cfg.Services) != nil {
		return nil, errors.New("couldn't understand the resolved Compose file")
	}
	var networks map[string]json.RawMessage
	var volumes map[string]struct{ Name string }
	if isSet(top["networks"]) && json.Unmarshal(top["networks"], &networks) != nil ||
		isSet(top["volumes"]) && json.Unmarshal(top["volumes"], &volumes) != nil {
		return nil, errors.New("couldn't understand the resolved Compose file")
	}
	cfg.Volumes = map[string]string{}
	for key, v := range volumes {
		cfg.Volumes[key] = v.Name
	}
	cfg.Secrets, cfg.Configs = top["secrets"], top["configs"]
	cfg.Networks = slices.Sorted(maps.Keys(networks))
	for name, v := range top {
		if isSet(v) {
			cfg.TopLevel = append(cfg.TopLevel, name)
		}
	}
	slices.Sort(cfg.TopLevel)
	for _, m := range unsetVar.FindAllSubmatch(stderr, -1) {
		cfg.UnsetVars = append(cfg.UnsetVars, string(m[1]))
	}
	slices.Sort(cfg.UnsetVars)
	cfg.UnsetVars = slices.Compact(cfg.UnsetVars)

	out, _, err = d.Run(ctx, append(slices.Clone(base), "--hash", "*")...)
	if err != nil {
		return nil, composeError(err, p)
	}
	maps.Copy(cfg.Hashes, hashes(out))
	if err := cfg.rehash(ctx, d, p, top); err != nil {
		return nil, err
	}
	for name := range cfg.Services {
		if cfg.Hashes[name] == "" {
			return nil, fmt.Errorf("Compose gave no fingerprint for %s", name)
		}
	}
	return cfg, nil
}

func hashes(out []byte) map[string]string {
	all := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) == 2 {
			all[f[0]] = f[1]
		}
	}
	return all
}

// rehash corrects the fingerprints of services that share another one's network,
// processes or memory. Compose fingerprints those after it has replaced the
// other service's name with its container, so they'd always look changed.
func (c *Config) rehash(ctx context.Context, d docker.Runner, p *Project, top map[string]json.RawMessage) error {
	services := map[string]map[string]json.RawMessage{}
	var sharing []string
	for name, svc := range c.Services {
		svc = maps.Clone(svc)
		services[name] = svc
		for _, key := range []string{"network_mode", "pid", "ipc"} {
			var mode string
			json.Unmarshal(svc[key], &mode)
			other, shares := strings.CutPrefix(mode, "service:")
			if !shares {
				continue
			}
			i := slices.IndexFunc(p.Containers, func(l Container) bool { return l.Service == other })
			if i < 0 {
				continue
			}
			svc[key], _ = json.Marshal("container:" + p.Containers[i].ID)
			sharing = append(sharing, name)
		}
	}
	if len(sharing) == 0 {
		return nil
	}
	top = maps.Clone(top)
	var err error
	if top["services"], err = json.Marshal(services); err != nil {
		return errors.New("couldn't work out which settings changed")
	}
	file, err := json.Marshal(top)
	if err != nil {
		return errors.New("couldn't work out which settings changed")
	}
	out, _, err := d.RunInput(ctx, bytes.NewReader(file), "compose", "--project-name", p.Name,
		"--project-directory", p.WorkingDir, "--env-file", "/dev/null", "--file", "-", "--profile", "*", "config", "--hash", "*")
	if err != nil {
		return composeError(err, p)
	}
	fixed := hashes(out)
	for _, name := range sharing {
		c.Hashes[name] = fixed[name]
	}
	return nil
}

// composeError leaves out Compose's own message, which can quote secrets.
func composeError(err error, p *Project) error {
	if errors.Is(err, docker.ErrNotInstalled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("Compose can't read %s; run \"docker compose config --quiet\" in %s to see why",
		strings.Join(p.Files, ", "), p.WorkingDir)
}

// Unescape returns a value from the resolved file as it really is. Compose
// doubles every dollar sign in its output.
func Unescape(s string) string { return strings.ReplaceAll(s, "$$", "$") }

// isSet reports whether a resolved setting has any effect. Compose prints some
// unused settings as null or as empty objects, possibly nested.
func isSet(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false // the setting isn't there at all
	}
	var v any
	return json.Unmarshal(raw, &v) != nil || hasValue(v)
}

func hasValue(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		for _, x := range v {
			if hasValue(x) {
				return true
			}
		}
		return false
	}
	return true
}
