package stack

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// SettingsFile is the optional file beside the Compose file that tells the tool
// about exceptions and extra checks.
const SettingsFile = "rehearse.yml"

// Settings are the contents of rehearse.yml. The exceptions make
// the rehearsal less complete, so the report repeats them.
type Settings struct {
	StartEmpty     []string         `yaml:"start_empty"`     // services whose stored data doesn't matter
	ReadOnly       []string         `yaml:"read_only"`       // host folders the copy reads directly
	IgnoreChanges  []string         `yaml:"ignore_changes"`  // service:/path, where files may change during the copy
	WithoutDevices []string         `yaml:"without_devices"` // services to run without their hardware
	Checks         map[string]Check `yaml:"checks"`
	Migrate        *Migration       `yaml:"migrate"`
	Timeout        time.Duration    `yaml:"timeout"`
}

// Migration is a command that migrates the app's data, for apps that don't do
// that when they start.
type Migration struct {
	Service string   `yaml:"service"` // whose image and settings the command uses
	Command []string `yaml:"command"` // the service's own if empty
}

// Check is a web request that shows whether a service works.
type Check struct {
	HTTP     string `yaml:"http"`
	Status   int    `yaml:"status"`
	Contains string `yaml:"contains"`
}

const defaultTimeout = 10 * time.Minute

// LoadSettings reads rehearse.yml, if there is one.
func LoadSettings(p *Project, cfg *Config) (*Settings, error) {
	s := &Settings{}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(p.Files[0]), SettingsFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("couldn't read %s: %w", SettingsFile, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a misspelled setting must not be ignored
	if err := dec.Decode(s); err != nil && !errors.Is(err, io.EOF) {
		var bad *yaml.TypeError
		if errors.As(err, &bad) {
			err = errors.New(strings.ReplaceAll(strings.Join(bad.Errors, "; "), " in type stack.Settings", ""))
		}
		return nil, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	if err := s.validate(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	return s, nil
}

func (s *Settings) validate(cfg *Config) error {
	known := func(setting, service string) error {
		if _, ok := cfg.Services[service]; !ok {
			return fmt.Errorf("%s names %q, which isn't a service in the Compose file", setting, service)
		}
		return nil
	}
	var errs []error
	for _, name := range s.StartEmpty {
		errs = append(errs, known("start_empty", name))
	}
	for _, name := range s.WithoutDevices {
		errs = append(errs, known("without_devices", name))
	}
	for i, p := range s.ReadOnly {
		if !filepath.IsAbs(p) {
			errs = append(errs, fmt.Errorf("read_only needs a full path, not %q", p))
		}
		s.ReadOnly[i] = filepath.Clean(p)
	}
	for _, entry := range s.IgnoreChanges {
		service, inside, _ := strings.Cut(entry, ":")
		if !path.IsAbs(inside) {
			errs = append(errs, fmt.Errorf("ignore_changes needs service:/path, not %q", entry))
			continue
		}
		errs = append(errs, known("ignore_changes", service))
	}
	for name, c := range s.Checks {
		errs = append(errs, known("checks", name))
		if !strings.HasPrefix(c.HTTP, "http://") && !strings.HasPrefix(c.HTTP, "https://") {
			errs = append(errs, fmt.Errorf("the check for %s needs an http address", name))
		}
		if c.Status == 0 {
			c.Status = 200
			s.Checks[name] = c
		}
	}
	if s.Migrate != nil {
		errs = append(errs, known("migrate", s.Migrate.Service))
	}
	if s.Timeout < 0 {
		errs = append(errs, errors.New("timeout can't be negative"))
	}
	if s.Timeout == 0 {
		s.Timeout = defaultTimeout
	}
	return errors.Join(errs...)
}
