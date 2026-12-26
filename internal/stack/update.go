package stack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Change is what updating would do to one service.
type Change struct {
	Service  string
	OldImage string // name the live container was started with; empty if the service is new
	NewImage string // name in the Compose file
	Old, New string // exact versions: a digest, or a local image ID

	ImageChanged    bool
	SettingsChanged bool // Compose would recreate it because its settings differ
	Added           bool // in the Compose file, but has no container yet
	BuiltLocally    bool // has a build section, so its new version isn't checked
	Local           bool // New is an image on this machine, not a registry digest
	Stopped         bool // has a container, but it isn't running
}

// Changed reports whether updating would do anything to the service.
func (c Change) Changed() bool { return c.ImageChanged || c.SettingsChanged || c.Added }

// Changes compares every service in use with the Compose file and the registry.
// Registries are only asked for a fingerprint: nothing is downloaded, and no
// local tag moves.
func Changes(ctx context.Context, d docker.Runner, p *Project, cfg *Config) ([]Change, error) {
	live := map[string][]Container{}
	for _, c := range p.Containers {
		live[c.Service] = append(live[c.Service], c)
	}

	var names []string
	for name, svc := range cfg.Services {
		if len(live[name]) > 0 || !isSet(svc["profiles"]) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	changes := make([]Change, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			changes[i], errs[i] = change(ctx, d, name, cfg, live[name])
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return changes, nil
}

// Unused describes a service that has no container, such as an optional one.
func Unused(ctx context.Context, d docker.Runner, cfg *Config, name string) (Change, error) {
	return change(ctx, d, name, cfg, nil)
}

func change(ctx context.Context, d docker.Runner, name string, cfg *Config, live []Container) (Change, error) {
	svc := cfg.Services[name]
	c := Change{Service: name, Added: len(live) == 0, Stopped: len(live) > 0, BuiltLocally: isSet(svc["build"])}
	var policy string
	for key, dst := range map[string]*string{"image": &c.NewImage, "pull_policy": &policy} {
		if isSet(svc[key]) && json.Unmarshal(svc[key], dst) != nil {
			return c, fmt.Errorf("%s: couldn't read its %s setting", name, key)
		}
	}
	for _, l := range live {
		c.OldImage = l.ImageRef
		c.Stopped = c.Stopped && !l.Running
		c.SettingsChanged = c.SettingsChanged || l.ConfigHash != cfg.Hashes[name]
	}
	if c.BuiltLocally {
		if len(live) > 0 {
			c.Old, c.New = live[0].ImageID, live[0].ImageID
		}
		return c, nil
	}
	if c.NewImage == "" {
		return c, fmt.Errorf("%s: has neither an image nor a build section", name)
	}

	var err error
	if policy == "never" {
		var img image
		img, err = inspectImage(ctx, d, c.NewImage)
		c.New, c.Local = img.ID, true
	} else {
		c.New, err = remoteDigest(ctx, d, c.NewImage)
	}
	if err != nil {
		return c, fmt.Errorf("%s: %w", name, err)
	}

	for _, l := range live {
		img, err := inspectImage(ctx, d, l.ImageID)
		if err != nil {
			return c, fmt.Errorf("%s: %w", name, err)
		}
		versions := []string{img.ID}
		for _, rd := range img.RepoDigests {
			if _, digest, ok := strings.Cut(rd, "@"); ok {
				versions = append(versions, digest)
			}
		}
		if slices.Contains(versions, c.New) {
			if c.Old == "" {
				c.Old = c.New
			}
			continue
		}
		c.ImageChanged = true
		c.Old = versions[len(versions)-1]
	}
	return c, nil
}

type image struct {
	ID          string `json:"Id"`
	RepoDigests []string
	Config      struct{ Volumes map[string]struct{} }
}

// ImageVolumes lists the folders an image asks Docker to keep in volumes.
func ImageVolumes(ctx context.Context, d docker.Runner, ref string) ([]string, error) {
	img, err := inspectImage(ctx, d, ref)
	return slices.Sorted(maps.Keys(img.Config.Volumes)), err
}

func inspectImage(ctx context.Context, d docker.Runner, ref string) (image, error) {
	out, stderr, err := d.Run(ctx, "image", "inspect", ref)
	if err != nil {
		return image{}, docker.Error("couldn't read the image "+ref, err, stderr)
	}
	var images []image
	if json.Unmarshal(out, &images) != nil || len(images) != 1 {
		return image{}, fmt.Errorf("couldn't understand Docker's description of %s", ref)
	}
	return images[0], nil
}

// remoteDigest returns the fingerprint of the version a registry serves now.
func remoteDigest(ctx context.Context, d docker.Runner, ref string) (string, error) {
	if _, digest, pinned := strings.Cut(ref, "@"); pinned {
		return digest, nil
	}
	out, stderr, err := d.Run(ctx, "buildx", "imagetools", "inspect", ref, "--format", "{{.Manifest.Digest}}")
	if err != nil {
		if strings.Contains(string(stderr), "not a docker command") || strings.Contains(string(stderr), "unknown flag: --format") {
			return "", errors.New("checking for new versions needs a current Docker buildx plugin (package docker-buildx-plugin)")
		}
		return "", docker.Error("couldn't look up "+ref, err, stderr)
	}
	digest := strings.TrimSpace(string(out))
	if !strings.HasPrefix(digest, "sha256:") {
		return "", fmt.Errorf("the registry gave no fingerprint for %s", ref)
	}
	return digest, nil
}
