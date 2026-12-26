package rehearsal

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Applied says what happened when the update was applied to the live stack.
type Applied struct {
	Touched  bool     // the live stack may have changed
	Problems []string // empty if it went well
}

// apply updates the live stack to exactly what was rehearsed, then checks it.
func (r *rehearsal) apply(ctx context.Context, in Input) *Applied {
	a := &Applied{}
	if err := r.tagImages(ctx, in); err != nil {
		a.Problems = strings.Split(err.Error(), "\n")
		return a
	}

	var names []string
	for _, s := range r.services {
		names = append(names, s.name)
	}
	a.Touched = true
	// Stopping half-way could leave the stack down, so Ctrl+C has to wait.
	if r.migration != nil {
		err := r.migrateLive(context.WithoutCancel(ctx), in)
		in.Step("the migration ran on the live stack", err == nil)
		if err != nil {
			a.Problems = []string{err.Error()}
			return a
		}
	}
	upErr := stack.Up(context.WithoutCancel(ctx), r.d, in.Project, names)
	in.Step("the update is on the live stack", upErr == nil)

	limited, cancel := context.WithTimeout(ctx, r.settings.Timeout)
	defer cancel()
	problems, err := r.hold(ctx, limited, target{
		containers: func(ctx context.Context) ([]container, error) { return r.projectContainers(ctx, in.Project.Name) },
		webChecks:  r.liveWebChecks,
		pages:      r.liveBrokenPages,
		updated:    true,
	}, upErr)
	if err == nil && len(problems) == 0 {
		err = r.runsRehearsed(ctx, in)
	}
	if err != nil {
		if ctx.Err() != nil {
			err = errors.New("interrupted")
		}
		problems = append(problems, problem{text: "the live stack couldn't be checked: " + err.Error()})
	}
	in.Step("the live stack works", len(problems) == 0)
	a.Problems = texts(problems)
	return a
}

// tagImages points the names in the Compose file at the rehearsed images. It
// fails without having changed anything if the stack is no longer the one that
// was rehearsed.
func (r *rehearsal) tagImages(ctx context.Context, in Input) error {
	if err := stack.Unchanged(ctx, r.d, in.Project, in.Config); err != nil {
		return err
	}
	type tag struct{ name, image, old string }
	var tags []tag
	for _, s := range r.all() {
		if s.base != nil {
			continue // the same image as that service
		}
		name := s.change.NewImage
		if s.change.BuiltLocally {
			name = s.change.OldImage
		}
		old := stack.ImageID(ctx, r.d, name)
		want := stack.ImageID(ctx, r.d, s.afterImage)
		if want == "" {
			return fmt.Errorf("the rehearsed image of %s is gone", s.name)
		}
		switch {
		case old == want:
		case s.change.BuiltLocally:
			return fmt.Errorf("%s was rebuilt since it was started, and that build wasn't rehearsed", s.name)
		case strings.Contains(name, "@"): // names one exact image already
		default:
			tags = append(tags, tag{name, s.afterImage, old})
		}
	}
	if err := r.run.KeepDownloads(ctx); err != nil {
		return err
	}
	for i, t := range tags {
		_, stderr, err := r.d.Run(ctx, "tag", t.image, t.name)
		if err == nil {
			continue
		}
		// Put back the earlier ones, so that nothing applies a part of the update.
		for _, done := range tags[:i] {
			if done.old != "" {
				r.d.Run(context.WithoutCancel(ctx), "tag", done.old, done.name)
			} else {
				r.d.Run(context.WithoutCancel(ctx), "rmi", done.name)
			}
		}
		return docker.Error("couldn't name the image "+t.name, err, stderr)
	}
	return nil
}

// runsRehearsed makes sure that the live containers use the rehearsed images.
func (r *rehearsal) runsRehearsed(ctx context.Context, in Input) error {
	all, err := r.projectContainers(ctx, in.Project.Name)
	if err != nil {
		return err
	}
	for _, c := range all {
		if s := r.service(c.service()); s != nil && c.Image != stack.ImageID(ctx, r.d, s.afterImage) {
			return fmt.Errorf("%s doesn't run the image that was rehearsed", s.name)
		}
	}
	return nil
}

// liveWebChecks makes the requests from rehearse.yml to the live stack, from
// beside each service, so that names work as they do for the service itself.
func (r *rehearsal) liveWebChecks(ctx context.Context, all []container) ([]problem, error) {
	return r.request(ctx, beside(all))
}

func (r *rehearsal) liveBrokenPages(ctx context.Context, all []container) ([]problem, error) {
	return r.brokenPages(ctx, all, beside(all))
}

// beside finds the network of a service's own container.
func beside(all []container) func(*service) string {
	return func(s *service) string {
		for _, c := range all {
			if c.service() == s.name && c.State.Status == "running" {
				return "container:" + c.ID
			}
		}
		return ""
	}
}
