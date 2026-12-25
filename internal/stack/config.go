package stack

import (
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
	Hashes    map[string]string // Compose's own fingerprint of each service's settings
	UnsetVars []string          // variables the file uses that have no value here
}

var unsetVar = regexp.MustCompile(`The \\?"([A-Za-z0-9_]+)\\?" variable is not set`)

// LoadConfig asks Compose to resolve the project's files as they are on disk now.
func LoadConfig(ctx context.Context, d docker.Runner, p *Project) (*Config, error) {
	base := []string{"compose", "--project-name", p.Name, "--project-directory", p.WorkingDir}
	for _, f := range p.Files {
		base = append(base, "--file", f)
	}
	for _, f := range p.EnvFiles {
		base = append(base, "--env-file", f)
	}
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
	if isSet(top["networks"]) && json.Unmarshal(top["networks"], &networks) != nil {
		return nil, errors.New("couldn't understand the resolved Compose file")
	}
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
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) == 2 {
			cfg.Hashes[f[0]] = f[1]
		}
	}
	for name := range cfg.Services {
		if cfg.Hashes[name] == "" {
			return nil, fmt.Errorf("Compose gave no fingerprint for %s", name)
		}
	}
	return cfg, nil
}

// composeError leaves out Compose's own message, which can quote secrets.
func composeError(err error, p *Project) error {
	if errors.Is(err, docker.ErrNotInstalled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("Compose can't read %s; run \"docker compose config --quiet\" in %s to see why",
		strings.Join(p.Files, ", "), p.WorkingDir)
}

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
