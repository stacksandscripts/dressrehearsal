package sandbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// kinds lists what a run can create, in the order it has to be removed.
var kinds = []struct {
	name         string
	list, remove []string
}{
	{"containers", []string{"ps", "--all", "--quiet", "--no-trunc"}, []string{"rm", "--force", "--volumes"}},
	{"downloaded images", nil, nil}, // see removeDownloads
	{"networks", []string{"network", "ls", "--quiet", "--no-trunc"}, []string{"network", "rm"}},
	{"volumes", []string{"volume", "ls", "--quiet"}, []string{"volume", "rm", "--force"}},
	{"images", []string{"images", "--quiet", "--no-trunc"}, []string{"rmi", "--force"}},
}

// remove deletes everything that carries the run's label, and nothing else.
// It keeps going until two looks in a row find nothing, because Docker may still
// be finishing a request from a command that was killed.
func remove(ctx context.Context, d docker.Runner, id string) error {
	return removeSome(ctx, d, id, false)
}

// removeSome can leave the images of a run, and the notes about them, for later.
func removeSome(ctx context.Context, d docker.Runner, id string, keepImages bool) error {
	if !validID(id) {
		return errors.New("refusing to clean up without a valid run ID")
	}
	var left []string
	var lastErr error
	clear := 0
	for range 20 {
		left, lastErr = nil, nil
		for _, k := range kinds {
			if keepImages && strings.HasSuffix(k.name, "images") {
				continue
			}
			if k.list == nil {
				if err := removeDownloads(ctx, d, id); err != nil {
					return err
				}
				continue
			}
			out, stderr, err := d.Run(ctx, append(slices.Clone(k.list), "--filter", "label="+labelRun+"="+id)...)
			if err != nil {
				return docker.Error("couldn't list what to clean up", err, stderr)
			}
			ids := slices.Compact(slices.Sorted(slices.Values(strings.Fields(string(out)))))
			if keepImages && k.name == "volumes" {
				notes, err := imageNotes(ctx, d, id)
				if err != nil {
					return err
				}
				ids = slices.DeleteFunc(ids, func(v string) bool { return slices.Contains(notes, v) })
			}
			if len(ids) == 0 {
				continue
			}
			left = append(left, fmt.Sprintf("%d %s", len(ids), k.name))
			if _, stderr, err := d.Run(ctx, append(slices.Clone(k.remove), ids...)...); err != nil {
				lastErr = docker.Error("couldn't remove "+k.name, err, stderr)
			}
		}
		if len(left) > 0 {
			clear = 0
		} else if clear++; clear == 2 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("clean-up was cut short: %w", ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}
	return fmt.Errorf("couldn't clean up run %s, which still has %s (%v)", id, strings.Join(left, ", "), lastErr)
}

// removeDownloads removes the images that the run noted before downloading them.
// Failures don't matter: the image may never have arrived, or the user may have
// started using it, in which case Docker rightly refuses.
func removeDownloads(ctx context.Context, d docker.Runner, id string) error {
	out, stderr, err := d.Run(ctx, "volume", "ls", "--filter", "label="+labelRun+"="+id,
		"--filter", "label="+labelImage, "--format", fmt.Sprintf("{{.Label %q}}", labelImage))
	if err != nil {
		return docker.Error("couldn't list what to clean up", err, stderr)
	}
	for _, ref := range strings.Fields(string(out)) {
		d.Run(ctx, "rmi", ref)
	}
	return nil
}

// imageNotes lists the volumes that note which images the run downloaded.
func imageNotes(ctx context.Context, d docker.Runner, id string) ([]string, error) {
	out, stderr, err := d.Run(ctx, "volume", "ls", "--quiet", "--filter", "label="+labelRun+"="+id, "--filter", "label="+labelImage)
	if err != nil {
		return nil, docker.Error("couldn't list what to clean up", err, stderr)
	}
	return strings.Fields(string(out)), nil
}

// Sweep removes what earlier runs left behind when they were killed or the
// machine lost power. It returns the runs it cleaned up, and those it left
// alone because they may still be going.
func Sweep(ctx context.Context, d docker.Runner) (cleaned, active []string, err error) {
	me, err := self()
	if err != nil {
		return nil, nil, fmt.Errorf("couldn't identify this process: %w", err)
	}
	owners, err := runs(ctx, d)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(owners)) {
		if o, ok := parseOwner(owners[id]); !ok || !o.gone(me) {
			active = append(active, id)
			continue
		}
		if err := remove(ctx, d, id); err != nil {
			return cleaned, active, err
		}
		cleaned = append(cleaned, id)
	}
	return cleaned, active, nil
}

// runs maps the ID of every run that has something on this host to its owner.
func runs(ctx context.Context, d docker.Runner) (map[string]string, error) {
	filter := []string{"--filter", "label=" + labelRun}
	format := []string{"--format", fmt.Sprintf(`{{.Label %q}} {{.Label %q}}`, labelRun, labelOwner)}

	found := map[string]string{}
	add := func(out []byte) {
		for line := range strings.Lines(string(out)) {
			if id, o, _ := strings.Cut(strings.TrimSpace(line), " "); validID(id) {
				found[id] = o
			}
		}
	}
	for _, list := range [][]string{{"ps", "--all"}, {"network", "ls"}, {"volume", "ls"}} {
		out, stderr, err := d.Run(ctx, slices.Concat(list, filter, format)...)
		if err != nil {
			return nil, docker.Error("couldn't look for earlier runs", err, stderr)
		}
		add(out)
	}
	// Listing images can't print labels, so look at each one.
	out, stderr, err := d.Run(ctx, slices.Concat([]string{"images", "--quiet", "--no-trunc"}, filter)...)
	if err != nil {
		return nil, docker.Error("couldn't look for earlier runs", err, stderr)
	}
	for _, image := range strings.Fields(string(out)) {
		out, _, err := d.Run(ctx, "image", "inspect", image, "--format",
			fmt.Sprintf(`{{index .Config.Labels %q}} {{index .Config.Labels %q}}`, labelRun, labelOwner))
		if err == nil { // it may have been removed since
			add(out)
		}
	}
	return found, nil
}
