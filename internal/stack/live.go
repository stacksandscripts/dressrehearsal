package stack

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Unchanged fails if the stack isn't as it was when p and cfg were read. The
// rehearsal would then say nothing about what applying the update does.
func Unchanged(ctx context.Context, d docker.Runner, p *Project, cfg *Config) error {
	now, err := Find(ctx, d, p.Name)
	if err != nil {
		return err
	}
	type state struct {
		id, image string
		running   bool
	}
	states := func(p *Project) []state {
		var all []state
		for _, c := range p.Containers {
			all = append(all, state{c.ID, c.ImageID, c.Running})
		}
		slices.SortFunc(all, func(a, b state) int { return cmp.Compare(a.id, b.id) })
		return all
	}
	if !slices.Equal(states(now), states(p)) {
		return errors.New("its containers changed during the rehearsal")
	}
	config, err := LoadConfig(ctx, d, now)
	if err != nil {
		return err
	}
	if !slices.Equal(now.Files, p.Files) || !reflect.DeepEqual(config, cfg) {
		return errors.New("its Compose configuration changed during the rehearsal")
	}
	return nil
}

// Up applies the project's files to the live stack, only with images that are
// already here. It names the services, so that optional ones stay off. Compose's
// message is left out of the error, because it can quote secrets.
func Up(ctx context.Context, d docker.Runner, p *Project, services []string) error {
	_, _, err := d.Run(ctx, append(append(p.composeArgs(), "up", "--detach", "--no-build", "--pull", "never"), services...)...)
	return err
}

// Migrate runs a service's migration command on the live stack, after updating
// what it depends on. The container is kept if the command fails, for its logs.
// started is false if the command never ran.
func Migrate(ctx context.Context, d docker.Runner, p *Project, dependencies []string, service string, command []string, name string) (started bool, err error) {
	if len(dependencies) > 0 {
		if err := Up(ctx, d, p, dependencies); err != nil {
			return false, err
		}
	}
	args := append(p.composeArgs(), "run", "--no-TTY", "--pull", "never", "--name", name, service)
	_, _, err = d.Run(ctx, append(args, command...)...)
	if err != nil {
		_, _, missing := d.Run(ctx, "container", "inspect", name)
		return missing == nil, err
	}
	// It worked, so a container that stays behind is only untidy.
	d.Run(ctx, "container", "rm", name)
	return true, nil
}

// ImageID returns the exact image that a name stands for on this machine, or
// nothing if there isn't one.
func ImageID(ctx context.Context, d docker.Runner, ref string) string {
	img, err := inspectImage(ctx, d, ref)
	if err != nil {
		return ""
	}
	return img.ID
}
