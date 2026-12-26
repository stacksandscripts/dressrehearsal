package rehearsal

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// service is one service of the stack, and what the copy needs to run it.
type service struct {
	name     string
	change   stack.Change
	settings map[string]json.RawMessage
	live     []stack.Container
	count    int // containers it should have after the update

	before, after             []mount
	beforeImage, afterImage   string
	startEmpty, withoutDevice bool
	published                 []port
	base                      *service // for a migration, the running service it uses
}

// port is one that the Compose file publishes.
type port struct {
	Target   int
	Protocol string
}

// mount is storage for a container of the copy.
type mount struct {
	target    string
	source    sandbox.Source // zero if it starts empty and nothing else uses it
	subpath   string
	readOnly  bool
	noCopy    bool            // don't fill it from the image when it's empty
	mustExist bool            // Compose wouldn't create the folder
	tmpfs     json.RawMessage // set for a mount in memory, which is kept as it is
}

// composeMount is a volume of a service in the resolved Compose file.
type composeMount struct {
	Type, Source, Target string
	ReadOnly             bool `json:"read_only"`
	Bind                 struct {
		CreateHostPath *bool `json:"create_host_path"`
	}
	Volume struct {
		NoCopy  bool
		Subpath string
	}
}

// newService works out what a service stores and where, without changing or
// creating anything.
func newService(c stack.Change, live []stack.Container, cfg *stack.Config, s *stack.Settings) (*service, error) {
	svc := &service{
		name: c.Service, change: c, settings: cfg.Services[c.Service], live: live, count: 1,
		startEmpty:    slices.Contains(s.StartEmpty, c.Service),
		withoutDevice: slices.Contains(s.WithoutDevices, c.Service),
	}
	fail := func(format string, args ...any) (*service, error) {
		return nil, fmt.Errorf("%s: %s", c.Service, fmt.Sprintf(format, args...))
	}
	var deploy struct{ Replicas *int }
	var entries []json.RawMessage
	if !svc.read("deploy", &deploy) || !svc.read("scale", &svc.count) || !svc.read("volumes", &entries) || !svc.read("ports", &svc.published) {
		return fail("couldn't read its settings")
	}
	if deploy.Replicas != nil {
		svc.count = *deploy.Replicas
	}
	injected, err := svc.injected()
	if err != nil {
		return nil, err
	}

	// Compose reattaches unnamed volumes to the new container, so look in the live
	// ones for storage that the file doesn't name.
	var running []stack.Mount
	for i, l := range live {
		mounts := slices.SortedFunc(slices.Values(l.Mounts), func(a, b stack.Mount) int {
			return strings.Compare(a.Destination, b.Destination)
		})
		mounts = slices.DeleteFunc(mounts, func(m stack.Mount) bool { return injected[path.Clean(m.Destination)] })
		if i > 0 && !slices.Equal(mounts, running) {
			return fail("its containers don't all use the same storage, which this version can't copy")
		}
		running = mounts
	}

	configured := map[string]mount{}
	for _, raw := range entries {
		var m composeMount
		if json.Unmarshal(raw, &m) != nil {
			return fail("couldn't read its volumes")
		}
		for _, text := range []*string{&m.Source, &m.Target, &m.Volume.Subpath} {
			*text = stack.Unescape(*text)
		}
		to := mount{target: path.Clean(m.Target), readOnly: m.ReadOnly}
		switch m.Type {
		case "tmpfs":
			to.tmpfs = raw
		case "bind":
			to.source.Path = filepath.Clean(m.Source)
			to.noCopy = true
			to.mustExist = m.Bind.CreateHostPath != nil && !*m.Bind.CreateHostPath
		case "volume":
			to.noCopy, to.subpath = m.Volume.NoCopy, m.Volume.Subpath
			if m.Source != "" {
				if to.source.Volume = cfg.Volumes[m.Source]; to.source.Volume == "" {
					return fail("couldn't tell which volume %q is", m.Source)
				}
			}
		default:
			return fail("has a %q mount, which this version can't rehearse", m.Type)
		}
		configured[to.target] = to
	}

	before, after := map[string]mount{}, maps.Clone(configured)
	for _, m := range running {
		to := mount{target: path.Clean(m.Destination), readOnly: !m.RW}
		anonymous := false
		switch m.Type {
		case "volume":
			to.source.Volume = m.Name
			anonymous = isAnonymous(m.Name)
		case "bind":
			to.source.Path, to.noCopy = filepath.Clean(m.Source), true
		case "tmpfs":
			if to.tmpfs = configured[to.target].tmpfs; to.tmpfs == nil {
				to.tmpfs = json.RawMessage(`{"type":"tmpfs"}`)
			}
		default:
			return fail("has a %q mount, which this version can't rehearse", m.Type)
		}
		c, ok := configured[to.target]
		if ok && c.source == to.source && c.tmpfs == nil {
			to = c // the file knows details that Docker doesn't report
		}
		before[to.target] = to
		if anonymous && (!ok || c.source == sandbox.Source{} && c.tmpfs == nil) {
			after[to.target] = to
		}
	}
	svc.before, svc.after = byTarget(before), byTarget(after)
	return svc, nil
}

func byTarget(m map[string]mount) []mount {
	var all []mount
	for _, target := range slices.Sorted(maps.Keys(m)) {
		all = append(all, m[target])
	}
	return all
}

// isAnonymous reports whether Docker made up a volume's name.
func isAnonymous(name string) bool {
	return len(name) == 64 && strings.Trim(name, "0123456789abcdef") == ""
}

// read decodes a setting if the service has it, and reports whether that worked.
func (s *service) read(setting string, into any) bool {
	raw := s.settings[setting]
	return len(raw) == 0 || json.Unmarshal(raw, into) == nil
}

// injected lists where Compose puts the service's secrets and configs. Those come
// from the Compose file, not from the live container's mounts.
func (s *service) injected() (map[string]bool, error) {
	at := map[string]bool{}
	for setting, dir := range map[string]string{"secrets": "/run/secrets", "configs": "/"} {
		var refs []struct{ Source, Target string }
		if !s.read(setting, &refs) {
			return nil, fmt.Errorf("%s: couldn't read its %s", s.name, setting)
		}
		for _, r := range refs {
			target := r.Target
			if target == "" {
				target = r.Source
			}
			if !path.IsAbs(target) {
				target = path.Join(dir, target)
			}
			at[path.Clean(target)] = true
		}
	}
	return at, nil
}

// storage says what to do with each source that the services use.
type storage struct {
	copy   []sandbox.Source
	empty  []sandbox.Source // starts empty, because it is new or was declared
	direct []sandbox.Source // read by the copy as it is
	ignore map[sandbox.Source][]string
}

func planStorage(services []*service, s *stack.Settings, volumeExists func(string) bool) (*storage, error) {
	type use struct{ keep, start bool }
	uses := map[sandbox.Source]*use{}
	var order []sandbox.Source
	missing := map[sandbox.Source]bool{}
	directUsed := map[string]bool{}
	st := &storage{ignore: map[sandbox.Source][]string{}}

	for _, svc := range services {
		for _, m := range slices.Concat(svc.before, svc.after) {
			if (m.source == sandbox.Source{}) {
				continue
			}
			u, seen := uses[m.source]
			if !seen {
				u = &use{}
				uses[m.source] = u
				order = append(order, m.source)
				var err error
				if missing[m.source], err = isMissing(m, volumeExists); err != nil {
					return nil, fmt.Errorf("%s: %w", svc.name, err)
				}
			}
			if svc.startEmpty && !m.readOnly && !isFile(m.source) {
				u.start = true
			} else {
				u.keep = true
			}
		}
	}

	for _, src := range order {
		u := uses[src]
		direct := slices.IndexFunc(s.ReadOnly, func(dir string) bool { return within(src.Path, dir) })
		switch {
		case direct >= 0 && !missing[src]:
			directUsed[s.ReadOnly[direct]] = true
			st.direct = append(st.direct, src)
		case missing[src]:
			st.empty = append(st.empty, src)
		case u.start && u.keep:
			return nil, fmt.Errorf("%s can't start empty, because a service that isn't listed under start_empty uses it too", src)
		case u.start:
			for _, other := range order {
				if other != src && uses[other].keep && (within(other.Path, src.Path) || within(src.Path, other.Path)) {
					return nil, fmt.Errorf("%s can't start empty, because it overlaps with %s, which another service uses", src, other)
				}
			}
			st.empty = append(st.empty, src)
		default:
			st.copy = append(st.copy, src)
		}
	}
	for _, dir := range s.ReadOnly {
		if !directUsed[dir] {
			return nil, fmt.Errorf("%s: read_only lists %s, but no service mounts that folder or one inside it", stack.SettingsFile, dir)
		}
	}

	for _, entry := range s.IgnoreChanges {
		name, target, _ := strings.Cut(entry, ":")
		found := false
		for _, svc := range services {
			if svc.name != name {
				continue
			}
			for _, mounts := range [][]mount{svc.before, svc.after} {
				if m, rel, ok := holding(mounts, path.Clean(target)); ok && (m.source != sandbox.Source{}) {
					rel = path.Join(m.subpath, rel)
					if !slices.Contains(st.ignore[m.source], rel) {
						st.ignore[m.source] = append(st.ignore[m.source], rel)
					}
					found = true
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("%s: ignore_changes lists %s, which isn't in anything the service stores", stack.SettingsFile, entry)
		}
	}
	return st, nil
}

// holding finds the mount that a path in the container belongs to.
func holding(mounts []mount, target string) (best mount, rel string, ok bool) {
	for _, m := range mounts {
		if within(target, m.target) && len(m.target) >= len(best.target) {
			r, _ := filepath.Rel(m.target, target)
			best, rel, ok = m, r, true
		}
	}
	return best, rel, ok
}

func isMissing(m mount, volumeExists func(string) bool) (bool, error) {
	if m.source.Volume != "" {
		return !volumeExists(m.source.Volume), nil
	}
	_, err := os.Stat(m.source.Path)
	if !errors.Is(err, fs.ErrNotExist) {
		return false, nil // copying it reports any other problem
	}
	if m.mustExist {
		return true, fmt.Errorf("mounts %s, which doesn't exist", m.source.Path)
	}
	return true, nil
}

func isFile(s sandbox.Source) bool {
	if s.Path == "" {
		return false
	}
	info, err := os.Stat(s.Path)
	return err == nil && !info.IsDir()
}

// within reports whether path is dir or somewhere below it.
func within(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// exactImage adds a digest to an image name in place of its tag.
func exactImage(name, digest string) string {
	name, _, _ = strings.Cut(name, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name + "@" + digest
}
