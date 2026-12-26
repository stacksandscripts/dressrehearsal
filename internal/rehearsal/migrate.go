package rehearsal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Some apps migrate their data with a command of its own, which somebody runs
// between updating the database and starting the new app. rehearse.yml can name
// it. The copy then does the same steps in the same order as the live stack.

// migrationName is the copy's name for the container that runs the command.
const migrationName = "rehearse-migration"

// newMigration describes the container for the migration command, the way
// "docker compose run" would make it. It returns nil if there is none.
func (r *rehearsal) newMigration(ctx context.Context, in Input) (*service, error) {
	want := in.Settings.Migrate
	if want == nil {
		return nil, nil
	}
	if _, taken := in.Config.Services[migrationName]; taken {
		return nil, fmt.Errorf("a service is called %s, which is the name this tool gives to the migration", migrationName)
	}
	base := r.service(want.Service)
	var c stack.Change
	if base != nil {
		c = base.change
	} else {
		var err error
		if c, err = stack.Unused(ctx, r.d, in.Config, want.Service); err != nil {
			return nil, err
		}
	}
	c.Added = true
	s, err := newService(c, nil, in.Config, in.Settings)
	if err != nil {
		return nil, err
	}
	for _, name := range s.dependencies() {
		if r.service(name) == nil {
			return nil, fmt.Errorf("%s: %s depends on %s, which isn't part of the running stack", stack.SettingsFile, want.Service, name)
		}
	}
	s.name, s.base, s.count = migrationName, base, 1
	s.settings = maps.Clone(s.settings)
	// It must not answer to the name of the service it is made from.
	for _, key := range []string{"container_name", "healthcheck", "restart", "scale"} {
		delete(s.settings, key)
	}
	var networks map[string]any
	var deploy struct {
		Resources json.RawMessage `json:"resources,omitempty"`
	}
	if !s.read("networks", &networks) || !s.read("deploy", &deploy) {
		return nil, fmt.Errorf("%s: couldn't read its settings", want.Service)
	}
	for name := range networks {
		networks[name] = nil
	}
	set := map[string]any{"networks": networks, "deploy": deploy}
	if len(want.Command) > 0 {
		var command []string
		for _, arg := range want.Command {
			command = append(command, escape(arg))
		}
		set["command"] = command
	}
	for key, v := range set {
		if s.settings[key], err = json.Marshal(v); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *service) dependencies() []string {
	var deps map[string]json.RawMessage
	s.read("depends_on", &deps)
	return slices.Sorted(maps.Keys(deps))
}

// all lists the services of the stack, and the migration if there is one.
func (r *rehearsal) all() []*service {
	if r.migration == nil {
		return r.services
	}
	return append(slices.Clone(r.services), r.migration)
}

// migrate runs the migration on the copy, after what it depends on.
func (r *rehearsal) migrate(ctx context.Context, file []byte) ([]problem, error) {
	limited, cancel := context.WithTimeout(ctx, r.settings.Timeout)
	defer cancel()
	upErr := r.compose(limited, file, "up", "--detach", "--no-recreate", "--pull", "never", migrationName)
	find := func() (container, []container, error) {
		all, err := r.containers(ctx)
		if err != nil {
			return container{}, nil, err
		}
		i := slices.IndexFunc(all, func(c container) bool { return c.service() == migrationName })
		if i < 0 {
			return container{}, nil, errors.New("couldn't find the container that runs the migration")
		}
		return all[i], all, nil
	}
	c, all, err := find()
	if err != nil {
		return nil, err
	}
	switch {
	case limited.Err() != nil:
		return []problem{{text: "time ran out before the migration could start"}}, ctx.Err()
	case c.State.Status == "created" && c.State.ExitCode != 0:
		return []problem{{"the migration command couldn't be started", true}}, nil
	case upErr != nil:
		_, problems, _ := r.look(all, true, nil)
		if slices.ContainsFunc(problems, func(p problem) bool { return p.broken }) {
			problems = slices.DeleteFunc(problems, func(p problem) bool { return !p.broken })
		}
		return append(problems, problem{text: "Compose couldn't start what the migration depends on"}), nil
	}

	out, _, err := r.d.Run(limited, "wait", c.ID)
	if limited.Err() != nil {
		return []problem{{text: "the migration was still running when time ran out"}}, ctx.Err()
	}
	code, parseErr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || parseErr != nil {
		return nil, errors.New("couldn't tell how the migration ended")
	}
	if c, _, err = find(); err != nil {
		return nil, err
	}
	switch {
	case c.State.OOMKilled:
		return []problem{{text: "the migration ran out of memory"}}, nil
	case code == 0:
		return nil, nil
	case len(r.migration.dependencies()) == 0:
		return []problem{{text: fmt.Sprintf("the migration command stopped with error code %d; if it needs another service, such as the database, add that under depends_on for %s in the Compose file",
			code, r.settings.Migrate.Service)}}, nil
	}
	return []problem{{fmt.Sprintf("the migration command stopped with error code %d", code), true}}, nil
}

// migrateLive runs the migration on the live stack.
func (r *rehearsal) migrateLive(ctx context.Context, in Input) error {
	name := in.Project.Name + "-migration-" + r.run.ID
	m := in.Settings.Migrate
	started, err := stack.Migrate(ctx, r.d, in.Project, r.migration.dependencies(), m.Service, m.Command, name)
	switch {
	case err == nil:
		return nil
	case !started:
		return errors.New("the migration couldn't be started on the live stack, so the rest of the update wasn't applied")
	}
	return fmt.Errorf("the migration failed on the live stack, so the rest of the update wasn't applied. "+
		"The data may be partly migrated. \"docker logs %s\" shows what happened", name)
}
