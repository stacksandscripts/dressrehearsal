package rehearsal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

const (
	labelProject = "com.docker.compose.project"
	labelService = "com.docker.compose.service"
	labelOneOff  = "com.docker.compose.oneoff"
)

// container is what Docker says about one container of the copy.
type container struct {
	ID           string `json:"Id"`
	Name         string
	Image        string // the exact image it runs
	RestartCount int
	State        struct {
		Status    string
		ExitCode  int
		OOMKilled bool
		StartedAt string
		Error     string
		Health    *struct {
			Status string
			Log    []struct {
				ExitCode int
				Output   string
			}
		}
	}
	Config struct {
		Image        string
		Labels       map[string]string
		ExposedPorts map[string]struct{}
	}
	HostConfig struct {
		Privileged, PublishAllPorts            bool
		NetworkMode, PidMode, IpcMode, UTSMode string
		UsernsMode                             string
		CapAdd, SecurityOpt, DeviceCgroupRules []string
		VolumesFrom                            []string
		Devices, DeviceRequests                []json.RawMessage
		PortBindings                           map[string][]json.RawMessage
		LogConfig                              struct{ Type string }
		RestartPolicy                          struct{ Name string }
	}
	NetworkSettings struct{ Networks map[string]json.RawMessage }
	Mounts          []struct {
		Type, Name, Source, Destination string
		RW                              bool
	}
}

func (c container) service() string { return c.Config.Labels[labelService] }

// containers lists the copy's containers.
func (r *rehearsal) containers(ctx context.Context) ([]container, error) {
	return r.projectContainers(ctx, r.run.Project())
}

func (r *rehearsal) projectContainers(ctx context.Context, project string) ([]container, error) {
	out, stderr, err := r.d.Run(ctx, "ps", "--all", "--quiet", "--no-trunc", "--filter", "label="+labelProject+"="+project)
	if err != nil {
		return nil, docker.Error("couldn't list the containers", err, stderr)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	out, _, err = r.d.Run(ctx, append([]string{"container", "inspect"}, ids...)...)
	if err != nil {
		return nil, errors.New("couldn't read the containers")
	}
	var all []container
	if json.Unmarshal(out, &all) != nil {
		return nil, errors.New("couldn't understand Docker's description of the containers")
	}
	// Containers from "docker compose run" aren't part of the stack.
	return slices.DeleteFunc(all, func(c container) bool { return strings.EqualFold(c.Config.Labels[labelOneOff], "true") }), nil
}

// compose runs a Compose command on the copy. Compose can quote the file in its
// errors, so they are never shown.
func (r *rehearsal) compose(ctx context.Context, file []byte, args ...string) error {
	base := []string{"compose", "--project-name", r.run.Project(), "--project-directory", "/",
		"--env-file", "/dev/null", "--file", "-"}
	_, _, err := r.d.RunInput(ctx, bytes.NewReader(file), append(base, args...)...)
	return err
}

// create makes the containers without starting them, then has Docker confirm
// that they are as harmless as they were meant to be.
func (r *rehearsal) create(ctx context.Context, file []byte, updated bool) error {
	// Recreating everything means that a container that stopped earlier can't be
	// mistaken for one that stopped because of the update.
	if err := r.compose(ctx, file, "up", "--no-start", "--force-recreate", "--pull", "never"); err != nil {
		return fmt.Errorf("Compose couldn't create the copy: %w", err)
	}
	all, err := r.containers(ctx)
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for _, c := range all {
		ours[c.ID] = true
	}
	found := map[string]int{}
	for _, c := range all {
		found[c.service()]++
		if problem := r.audit(c, ours); problem != "" {
			return fmt.Errorf("the copy of %s wasn't started, because %s", c.service(), problem)
		}
	}
	for _, s := range r.all() {
		want, image := s.count, s.beforeImage
		if updated {
			image = s.afterImage
		} else if s.change.Added {
			want = 0
		}
		if found[s.name] != want {
			return fmt.Errorf("the copy has %d containers for %s instead of %d", found[s.name], s.name, want)
		}
		for _, c := range all {
			if c.service() == s.name && c.Config.Image != image {
				return fmt.Errorf("the copy of %s doesn't use the image it should", s.name)
			}
		}
	}
	return nil
}

// audit says what is wrong with a container that hasn't been started yet. It
// looks at the result rather than the file, in case an image, Docker's own
// settings or a mistake here added something.
func (r *rehearsal) audit(c container, ours map[string]bool) string {
	h := c.HostConfig
	shared := func(mode string, harmless ...string) bool {
		id, joined := strings.CutPrefix(mode, "container:")
		return !(joined && ours[id]) && !slices.Contains(harmless, mode)
	}
	networks := map[string]bool{"none": true}
	for _, full := range r.world.networks {
		networks[full] = true
	}
	for name := range c.NetworkSettings.Networks {
		if !networks[name] {
			return "it is on a network that isn't isolated"
		}
	}
	switch {
	case !networks[h.NetworkMode] && shared(h.NetworkMode):
		return "its network isn't isolated"
	case h.Privileged || len(h.CapAdd) > 0 || slices.ContainsFunc(h.SecurityOpt, func(o string) bool {
		return !strings.HasPrefix(o, "no-new-privileges")
	}):
		return "it has more rights than an ordinary container"
	case len(h.Devices)+len(h.DeviceRequests)+len(h.DeviceCgroupRules) > 0:
		return "it can use hardware"
	case shared(h.PidMode, "") || shared(h.IpcMode, "", "private", "shareable", "none") ||
		shared(h.UTSMode, "", "private") || shared(h.UsernsMode, "", "private"):
		return "it shares part of the host system"
	case h.PublishAllPorts || len(h.PortBindings) > 0:
		return "it publishes ports"
	case len(h.VolumesFrom) > 0:
		return "it uses another container's storage"
	case h.LogConfig.Type != "json-file":
		return "its logs would go somewhere else"
	case h.RestartPolicy.Name != "" && h.RestartPolicy.Name != "no" && h.RestartPolicy.Name != "on-failure":
		return "it would come back after a reboot"
	}
	for k, v := range r.world.labels {
		if c.Config.Labels[k] != v {
			return "clean-up wouldn't find it"
		}
	}
	for _, m := range c.Mounts {
		allowed := false
		switch m.Type {
		case "tmpfs":
			allowed = true
		case "volume":
			allowed = r.volumes[m.Name]
		case "bind":
			allowed = !m.RW && r.binds[m.Source]
		}
		if !allowed {
			return fmt.Sprintf("its storage at %s isn't a copy", m.Destination)
		}
	}
	return ""
}

// Timings of the checks. They are variables so that tests don't take minutes.
var (
	HoldFor      = time.Minute     // everything must keep working for this long
	unhealthyFor = 3 * time.Minute // some apps report as unhealthy while they migrate
	pollEvery    = 2 * time.Second
)

// problem is a reason that a check didn't pass.
type problem struct {
	text   string
	broken bool // the app is at fault. Otherwise the check wasn't conclusive.
}

func (p problem) String() string { return p.text }

// start runs the copy and waits until it has worked for long enough. It returns
// what was wrong if it never did.
func (r *rehearsal) start(ctx context.Context, file []byte, updated bool) ([]problem, error) {
	limited, cancel := context.WithTimeout(ctx, r.settings.Timeout)
	defer cancel()
	args := []string{"up", "--detach", "--no-recreate", "--pull", "never"}
	if updated && r.migration != nil {
		// Without names, this would run the migration again.
		for _, s := range r.services {
			args = append(args, s.name)
		}
	}
	upErr := r.compose(limited, file, args...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return r.hold(ctx, limited, target{
		containers: r.containers,
		webChecks:  func(ctx context.Context, _ []container) ([]problem, error) { return r.webChecks(ctx, updated) },
		pages: func(ctx context.Context, all []container) ([]problem, error) {
			return r.brokenPages(ctx, all, r.networkOf)
		},
		updated: updated,
		load:    r.load,
	}, upErr)
}

// target is a set of containers to check: the copy's or the live stack's.
type target struct {
	containers func(context.Context) ([]container, error)
	webChecks  func(context.Context, []container) ([]problem, error)
	pages      func(context.Context, []container) ([]problem, error)
	updated    bool
	// load is nil for the live stack, where people use the app and being busy
	// is normal.
	load func(context.Context, []container) (sample, bool)
}

// hold waits until everything has worked for long enough, or limited runs out.
// upErr is the error from Compose, if it couldn't start everything.
func (r *rehearsal) hold(ctx, limited context.Context, t target, upErr error) ([]problem, error) {
	if upErr != nil && limited.Err() == nil {
		// Compose stops when a service that others wait for doesn't get going.
		all, err := t.containers(ctx)
		if err != nil {
			return nil, err
		}
		_, problems, _ := r.look(all, t.updated, nil)
		if !slices.ContainsFunc(problems, func(p problem) bool { return p.broken }) {
			problems = append(problems, problem{text: "Compose couldn't start every service"})
		}
		return problems, nil
	}

	w := newWatch()
	var goodSince time.Time
	previous := ""
	var samples []sample
	for {
		all, err := t.containers(ctx)
		if err != nil {
			return nil, err
		}
		final, problems, state := r.look(all, t.updated, w)
		if final {
			return problems, nil
		}
		if len(problems) == 0 {
			if problems, err = t.webChecks(ctx, all); err != nil {
				return nil, err
			}
			broken, err := t.pages(ctx, all)
			if err != nil {
				return nil, err
			}
			problems = append(problems, broken...)
		}
		if len(problems) == 0 && t.load != nil {
			if s, ok := t.load(ctx, all); ok {
				samples = append(samples, s)
			}
		}
		var busy []problem
		switch {
		case len(problems) > 0 || state != previous:
			goodSince = time.Time{}
			previous = state
			if len(problems) == 0 {
				goodSince = time.Now()
			}
		case goodSince.IsZero():
			goodSince = time.Now()
		case time.Since(goodSince) >= HoldFor:
			if t.load == nil {
				return nil, nil
			}
			recent := time.Now().Add(-HoldFor / 2)
			if len(samples) == 0 || samples[len(samples)-1].at.Before(recent) {
				break // nothing to go by yet
			}
			now := typical(samples, recent)
			if !t.updated {
				r.usualLoad = now
				return nil, nil
			}
			if busy = stillBusy(r.usualLoad, now); len(busy) == 0 {
				return nil, nil
			}
		}
		if limited.Err() != nil {
			if len(problems) == 0 {
				problems = busy
			}
			if len(problems) == 0 {
				problems = []problem{{text: fmt.Sprintf("time ran out before everything had worked for %v without a restart", HoldFor)}}
			}
			return problems, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// watch remembers what earlier looks saw.
type watch struct{ unhealthySince map[string]time.Time }

func newWatch() *watch { return &watch{map[string]time.Time{}} }

// look compares the containers with how they should be. final means that waiting
// longer won't help. state changes whenever a container restarts.
func (r *rehearsal) look(all []container, updated bool, w *watch) (final bool, problems []problem, state string) {
	found := map[string]int{}
	var states []string
	for _, c := range all {
		name, s := c.service(), r.service(c.service())
		if s == nil {
			continue
		}
		found[name]++
		states = append(states, fmt.Sprint(c.ID, c.State.StartedAt, c.RestartCount))
		add := func(last, broken bool, format string, args ...any) {
			final = final || last
			problems = append(problems, problem{name + " " + fmt.Sprintf(format, args...), broken})
		}
		health := ""
		if c.State.Health != nil {
			health = c.State.Health.Status
		}
		if health != "unhealthy" && w != nil {
			delete(w.unhealthySince, c.ID)
		}
		switch {
		case c.State.OOMKilled:
			add(true, false, "ran out of memory")
		case c.State.Status == "exited" && c.State.ExitCode == 0:
			if !r.oneShot(s) {
				add(true, false, "stopped by itself without an error")
			}
		case c.State.Status == "exited" || c.State.Status == "dead":
			add(true, true, "stopped with error code %d", c.State.ExitCode)
		case c.State.Status == "created" && c.State.ExitCode != 0:
			add(true, true, "couldn't be started")
		case c.State.Status == "created":
			add(false, false, "was never started")
		case c.State.Status == "restarting":
			add(false, true, "keeps stopping with error code %d", c.State.ExitCode)
		case c.State.Status != "running":
			add(false, false, "is %s", c.State.Status)
		case health == "unhealthy" && w == nil:
			add(true, true, "fails its health check")
		case health == "unhealthy":
			if w.unhealthySince[c.ID].IsZero() {
				w.unhealthySince[c.ID] = time.Now()
			}
			add(time.Since(w.unhealthySince[c.ID]) >= unhealthyFor, true, "fails its health check")
		case w == nil && c.RestartCount > 0 && health != "healthy":
			// Compose gave up on it, and this is a moment between two crashes.
			add(true, true, "keeps stopping with an error")
		case health == "starting" && w == nil:
			add(false, false, "was still starting")
		case health == "starting":
			add(false, false, "was still starting when time ran out")
		}
	}
	for _, s := range r.services {
		if want := s.count; found[s.name] != want && (updated || !s.change.Added) {
			problems = append(problems, problem{fmt.Sprintf("%s has %d containers instead of %d", s.name, found[s.name], want), false})
		}
	}
	slices.Sort(states)
	return final, problems, strings.Join(states, " ")
}

// oneShot reports whether a service is meant to finish, such as one that only
// runs migrations.
func (r *rehearsal) oneShot(s *service) bool {
	if s.change.Stopped {
		return true
	}
	return slices.ContainsFunc(r.services, func(other *service) bool {
		var deps map[string]struct{ Condition string }
		return other.read("depends_on", &deps) && deps[s.name].Condition == "service_completed_successfully"
	})
}

func (r *rehearsal) service(name string) *service {
	for _, s := range r.services {
		if s.name == name {
			return s
		}
	}
	return nil
}

// tables lists the tables that have rows in the copy's databases. It stops the
// copy, because a SQLite file can only be read safely once nothing uses it.
func (r *rehearsal) tables(ctx context.Context, file []byte) (map[string]bool, error) {
	all, err := r.containers(ctx)
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	for _, live := range r.copies.Postgres {
		s := r.owner(live)
		i := slices.IndexFunc(all, func(c container) bool { return s != nil && c.service() == s.name })
		if i < 0 {
			return nil, errors.New("couldn't find the copy's Postgres server")
		}
		if err := r.postgresTables(ctx, s, all[i].ID, live, found); err != nil {
			return nil, fmt.Errorf("couldn't look at the tables in %s: %w", s.name, err)
		}
	}
	if err := r.compose(ctx, file, "stop"); err != nil {
		return nil, fmt.Errorf("couldn't stop the copy: %w", err)
	}
	sqlite, err := r.run.Tables(ctx, r.copies)
	for t := range sqlite {
		found[t] = true
	}
	return found, err
}

func (r *rehearsal) owner(liveID string) *service {
	for _, s := range r.services {
		for _, l := range s.live {
			if l.ID == liveID {
				return s
			}
		}
	}
	return nil
}

const (
	listDatabases = `SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate`
	// The first query writes one more for each table, and \gexec runs those.
	listTables = `SELECT format('SELECT %L WHERE EXISTS (SELECT 1 FROM %I.%I)', schemaname || '.' || tablename, schemaname, tablename)
FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema') \gexec
`
)

func (r *rehearsal) postgresTables(ctx context.Context, s *service, id, live string, found map[string]bool) error {
	user := "postgres"
	for _, l := range s.live {
		if u := l.Getenv("POSTGRES_USER"); l.ID == live && u != "" {
			user = u
		}
	}
	query := func(database, sql string) ([]string, error) {
		out, _, err := r.d.RunInput(ctx, strings.NewReader(sql+"\n"), "exec", "--interactive", id,
			"sh", "-c", `PGPASSWORD="$POSTGRES_PASSWORD" exec psql -X -q -A -t -v ON_ERROR_STOP=1 -U "$1" -d "$2"`,
			"sh", user, database)
		return strings.FieldsFunc(string(out), func(c rune) bool { return c == '\n' }), err
	}
	databases, err := query("template1", listDatabases)
	if err != nil {
		return err
	}
	for _, db := range databases {
		tables, err := query(db, listTables)
		if err != nil {
			return err
		}
		for _, t := range tables {
			found[fmt.Sprintf("%s in database %s (%s)", t, db, s.name)] = true
		}
	}
	return nil
}

// networkOwner follows services that share another one's network. It returns nil
// if there is no network at the end of that.
func (r *rehearsal) networkOwner(s *service) *service {
	for range r.services {
		mode, _ := s.networkMode()
		other, shares := strings.CutPrefix(mode, "service:")
		if mode == "" {
			return s
		}
		if !shares {
			return nil
		}
		if s = r.service(other); s == nil {
			return nil
		}
	}
	return nil
}

// networkOf returns the Docker name of a network that reaches a service.
func (r *rehearsal) networkOf(s *service) string {
	networks, _ := r.world.serviceNetworks(r.networkOwner(s))
	names := slices.Sorted(maps.Keys(networks))
	if len(names) == 0 {
		return "none"
	}
	return r.world.networks[names[0]]
}
