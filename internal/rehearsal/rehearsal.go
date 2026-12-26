// Package rehearsal runs an update on an isolated copy of a stack and decides
// whether it is safe.
package rehearsal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Verdict is the result of a rehearsal. The zero value is the cautious one.
type Verdict int

const (
	CantTell Verdict = iota
	Failed
	Safe
)

// Outcome is a verdict and the reasons for it.
type Outcome struct {
	Verdict   Verdict
	Reasons   []string
	NotTested []string // what the verdict doesn't cover
	Bytes     int64    // size of the copied data
	Copied    []sandbox.Taken
	Logs      string   // folder with the copy's logs, if they were saved
	LogsError string   // why they couldn't be saved
	Apply     *Applied // what happened to the live stack, if it was to be updated
}

// Input is what to rehearse.
type Input struct {
	Project  *stack.Project
	Config   *stack.Config
	Settings *stack.Settings
	Changes  []stack.Change
	Redactor *stack.Redactor
	Step     func(what string, ok bool) // called after each step, to show progress

	// Apply decides whether to update the live stack. It is only called after a
	// safe rehearsal, once the copy is gone. If it is nil, nothing is applied.
	Apply func(Outcome) bool
}

type rehearsal struct {
	d         docker.Runner
	run       *sandbox.Run
	settings  *stack.Settings
	redactor  *stack.Redactor
	services  []*service
	migration *service // runs the command that migrates the data, if there is one
	world     *world
	copies    *sandbox.Copies
	volumes   map[string]bool    // that containers of the copy may use
	binds     map[string]bool    // host paths that they may read
	pages     map[string]int     // status of each start page that worked before the update
	usualLoad map[string]float64 // how hard each service worked before the update
}

// Run rehearses the update and removes everything it created. An error means the
// same as CantTell.
func Run(ctx context.Context, d docker.Runner, in Input) (out Outcome, err error) {
	if _, _, err := sandbox.Sweep(ctx, d); err != nil {
		return out, err
	}
	run, err := sandbox.Start(ctx, d)
	if err != nil {
		return out, err
	}
	r := &rehearsal{d: d, run: run, settings: in.Settings, redactor: in.Redactor, volumes: map[string]bool{}, binds: map[string]bool{}}
	defer func() {
		// The containers are about to go, and their logs with them.
		if ctx.Err() == nil && (err != nil || out.Verdict != Safe) {
			var logErr error
			if out.Logs, logErr = r.saveLogs(ctx); logErr != nil {
				out.LogsError = logErr.Error()
			}
		}
		if closeErr := run.CloseCopy(ctx); closeErr != nil {
			err = errors.Join(err, closeErr)
		} else if err == nil {
			in.Step("cleaned up", true)
		}
		if err == nil && out.Verdict == Safe && in.Apply != nil && in.Apply(out) {
			out.Apply = r.apply(ctx, in)
		}
		if err == nil {
			err = ctx.Err()
		}
		closeErr := run.Close(ctx)
		if closeErr != nil && out.Apply != nil {
			// The live stack has its own result by now.
			out.Apply.Problems = append(out.Apply.Problems, closeErr.Error())
		} else if err = errors.Join(err, closeErr); err != nil && out.Apply != nil {
			err = nil
		}
	}()
	return r.rehearse(ctx, in)
}

func (r *rehearsal) rehearse(ctx context.Context, in Input) (out Outcome, err error) {
	for _, c := range in.Changes {
		var live []stack.Container
		for _, l := range in.Project.Containers {
			if l.Service == c.Service {
				live = append(live, l)
			}
		}
		s, err := newService(c, live, in.Config, in.Settings)
		if err != nil {
			return out, err
		}
		r.services = append(r.services, s)
	}
	if r.migration, err = r.newMigration(ctx, in); err != nil {
		return out, err
	}
	out.NotTested = notTested(in)
	if err := r.images(ctx); err != nil {
		return out, err
	}
	in.Step("the images are ready", true)
	if err := r.prepare(ctx, in); err != nil {
		return out, err
	}
	out.Bytes, out.Copied = r.copies.Bytes, r.copies.Taken

	before, err := r.world.compose(r.all(), false)
	if err != nil {
		return out, err
	}
	after, err := r.world.compose(r.all(), true)
	if err != nil {
		return out, err
	}

	if err := r.create(ctx, before, false); err != nil {
		return out, err
	}
	problems, err := r.start(ctx, before, false)
	if err != nil {
		return out, err
	}
	if len(problems) > 0 {
		in.Step("the current version works on the copy", false)
		out.Reasons = append([]string{"the current version didn't work on the copy either, so this says nothing about the update"}, texts(problems)...)
		return out, nil
	}
	if err := r.workingPages(ctx); err != nil {
		return out, err
	}
	had, err := r.tables(ctx, before)
	if err != nil {
		return out, err
	}
	in.Step("the current version works on the copy", true)

	if err := r.create(ctx, after, true); err != nil {
		return out, err
	}
	step := "the update works on the copy"
	if r.migration != nil {
		if problems, err = r.migrate(ctx, after); err != nil {
			return out, err
		}
		if len(problems) > 0 {
			step = "the migration ran on the copy"
		} else {
			in.Step("the migration ran on the copy", true)
		}
	}
	if len(problems) == 0 {
		if problems, err = r.start(ctx, after, true); err != nil {
			return out, err
		}
	}
	if len(problems) > 0 {
		in.Step(step, false)
		if slices.ContainsFunc(problems, func(p problem) bool { return p.broken }) {
			out.Verdict = Failed
		}
		out.Reasons = texts(problems)
		return out, nil
	}
	uncovered, err := r.uncovered(ctx)
	if err != nil {
		return out, err
	}
	have, err := r.tables(ctx, after)
	if err != nil {
		return out, err
	}
	in.Step("the update started on the copy", true)

	out.Reasons = append(uncovered, lost(had, have)...)
	if len(out.Reasons) == 0 {
		out.Verdict = Safe
	}
	return out, nil
}

// images decides exactly which image each service runs, and downloads new ones.
func (r *rehearsal) images(ctx context.Context) error {
	if err := r.run.CheckRoom(ctx); err != nil {
		return err
	}
	for _, s := range r.all() {
		c := s.change
		if len(s.live) > 0 {
			s.beforeImage, s.afterImage = s.live[0].ImageID, s.live[0].ImageID
			if slices.ContainsFunc(s.live, func(l stack.Container) bool { return l.ImageID != s.beforeImage }) {
				return fmt.Errorf("%s: its containers run different versions", s.name)
			}
		}
		switch {
		case s.base != nil:
			s.afterImage = s.base.afterImage
		case c.BuiltLocally && c.Added:
			return fmt.Errorf("%s: is new and has to be built, which this version can't rehearse", s.name)
		case c.BuiltLocally || !c.ImageChanged && !c.Added:
			continue
		case c.Local:
			s.afterImage = c.New
		default:
			s.afterImage = exactImage(c.NewImage, c.New)
			var platform string
			s.read("platform", &platform)
			if err := r.run.Pull(ctx, s.afterImage, platform); err != nil {
				return fmt.Errorf("%s: %w", s.name, err)
			}
		}
		// Docker would create volumes that the new image asks for, but nothing
		// would mark those as ours.
		targets, err := stack.ImageVolumes(ctx, r.d, s.afterImage)
		if err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		var inMemory []string
		if !s.read("tmpfs", &inMemory) {
			return fmt.Errorf("%s: couldn't read its tmpfs setting", s.name)
		}
		for _, t := range targets {
			t = path.Clean("/" + t)
			if !slices.ContainsFunc(s.after, func(m mount) bool { return m.target == t }) &&
				!slices.ContainsFunc(inMemory, func(m string) bool { dir, _, _ := strings.Cut(m, ":"); return path.Clean(dir) == t }) {
				s.after = append(s.after, mount{target: t})
			}
		}
	}
	return nil
}

// prepare builds the networks and the storage for the copy.
func (r *rehearsal) prepare(ctx context.Context, in Input) error {
	st, err := planStorage(r.all(), in.Settings, func(name string) bool { return r.run.HasVolume(ctx, name) })
	if err != nil {
		return err
	}
	for _, src := range st.direct {
		if err := r.run.CheckReadOnly(ctx, src.Path); err != nil {
			return err
		}
	}
	w := &world{
		project: in.Project.Name, labels: r.run.Labels(),
		places: map[sandbox.Source]place{}, fresh: map[string]string{},
		secrets: in.Config.Secrets, configs: in.Config.Configs,
	}
	r.world = w
	for name := range in.Settings.Checks {
		if s := r.service(name); s == nil || r.networkOwner(s) == nil {
			return fmt.Errorf("%s: the check for %s can't work, because that service isn't running on a network", stack.SettingsFile, name)
		}
	}
	if w.networks, err = r.run.Networks(ctx, networkNames(r.all(), in.Config)); err != nil {
		return err
	}
	in.Step("the copy is cut off from the network", true)

	if r.copies, err = r.run.Copy(ctx, sandbox.CopyInput{Sources: st.copy, Containers: live(in.Project), Ignore: st.ignore}); err != nil {
		return err
	}
	in.Step(fmt.Sprintf("copied data, %s", sandbox.Size(r.copies.Bytes)), true)

	for src, c := range r.copies.Where {
		w.places[src] = place{volume: c.Volume, subpath: c.Subpath, skip: c.Skipped}
		if !c.Skipped {
			r.volumes[c.Volume] = true
		}
	}
	for _, src := range st.empty {
		volume, err := r.empty(ctx)
		if err != nil {
			return err
		}
		w.places[src] = place{volume: volume}
	}
	for _, src := range st.direct {
		w.places[src] = place{path: src.Path}
		r.binds[src.Path] = true
	}
	for _, s := range r.all() {
		for _, m := range slices.Concat(s.before, s.after) {
			key := s.name + ":" + m.target
			if m.tmpfs != nil || (m.source != sandbox.Source{}) || w.fresh[key] != "" {
				continue
			}
			if s.count > 1 {
				return fmt.Errorf("%s: has several containers that each need their own storage, which this version can't copy", s.name)
			}
			if w.fresh[key], err = r.empty(ctx); err != nil {
				return err
			}
		}
	}
	for _, file := range injectedFiles(w.secrets, w.configs) {
		r.binds[file] = true
	}
	return nil
}

func (r *rehearsal) empty(ctx context.Context) (string, error) {
	volume, err := r.run.Volume(ctx)
	r.volumes[volume] = true
	return volume, err
}

// webChecks makes the requests from rehearse.yml to the copy.
func (r *rehearsal) webChecks(ctx context.Context, updated bool) ([]problem, error) {
	return r.request(ctx, func(s *service) string {
		if s.change.Added && !updated {
			return ""
		}
		return r.networkOf(s)
	})
}

// request makes the requests from rehearse.yml, each from the network that
// networkFor returns. It leaves out a service that has none.
func (r *rehearsal) request(ctx context.Context, networkFor func(*service) string) ([]problem, error) {
	var problems []problem
	for _, name := range slices.Sorted(maps.Keys(r.settings.Checks)) {
		network := networkFor(r.service(name))
		if network == "" {
			continue
		}
		c := r.settings.Checks[name]
		wrong, err := r.run.Get(ctx, network, sandbox.Get{URL: c.HTTP, Status: c.Status, Contains: c.Contains})
		if err != nil {
			return nil, err
		}
		if wrong != nil {
			problems = append(problems, problem{fmt.Sprintf("%s fails its web check: %v", name, wrong), true})
		}
	}
	return problems, nil
}

// uncovered lists the updated services that nothing really tested. That they
// started doesn't show that they work.
func (r *rehearsal) uncovered(ctx context.Context) ([]string, error) {
	all, err := r.containers(ctx)
	if err != nil {
		return nil, err
	}
	var reasons []string
	for _, s := range r.services {
		_, web := r.settings.Checks[s.name]
		// Its tables are read after the update, which takes a working server.
		database := slices.ContainsFunc(r.copies.Postgres, func(id string) bool { return r.owner(id) == s })
		if !s.change.Changed() || web || database || s.count == 0 {
			continue
		}
		if !slices.ContainsFunc(all, func(c container) bool {
			finished := c.State.Status == "exited" && c.State.ExitCode == 0
			healthy := c.State.Health != nil && c.State.Health.Status == "healthy"
			return c.service() == s.name && (finished || healthy)
		}) {
			reasons = append(reasons, fmt.Sprintf("%s started, but it has no health check, so nothing shows that it works; add a web check for it to %s",
				s.name, stack.SettingsFile))
		}
	}
	return reasons, nil
}

// lost describes tables that had rows before the update and don't have any now.
func lost(had, have map[string]bool) []string {
	var gone []string
	for _, t := range slices.Sorted(maps.Keys(had)) {
		if !have[t] {
			gone = append(gone, t)
		}
	}
	const most = 5
	var reasons []string
	for _, t := range gone[:min(len(gone), most)] {
		reasons = append(reasons, "the update emptied or removed the table "+t)
	}
	if len(gone) > most {
		reasons = append(reasons, fmt.Sprintf("the update emptied or removed %d more tables", len(gone)-most))
	}
	return reasons
}

func notTested(in Input) []string {
	s := in.Settings
	var all []string
	add := func(format string, args ...any) { all = append(all, fmt.Sprintf(format, args...)) }
	for _, c := range in.Changes {
		if c.BuiltLocally {
			add("rebuilding %s, which kept its current image", c.Service)
		}
	}
	for _, name := range s.StartEmpty {
		add("the data of %s, which started empty", name)
	}
	for _, dir := range s.ReadOnly {
		add("writing to %s", dir)
	}
	for _, entry := range s.IgnoreChanges {
		add("whether files in %s were copied at one moment", entry)
	}
	for _, name := range s.WithoutDevices {
		add("the hardware of %s", name)
	}
	add("anything that needs the internet or a feature the checks don't use")
	return all
}

func texts(problems []problem) []string {
	// What is broken explains the rest, so it comes first.
	slices.SortStableFunc(problems, func(a, b problem) int { return cmp.Compare(rank(a), rank(b)) })
	var all []string
	for _, p := range problems {
		if s := strings.TrimSpace(p.text); !slices.Contains(all, s) {
			all = append(all, s)
		}
	}
	return all
}

func rank(p problem) int {
	if p.broken {
		return 0
	}
	return 1
}

// live describes the stack's containers for copying.
func live(p *stack.Project) []sandbox.Container {
	var all []sandbox.Container
	for _, c := range p.Containers {
		lc := sandbox.Container{
			ID:               c.ID,
			Image:            c.ImageID,
			Running:          c.Running,
			PostgresUser:     c.Getenv("POSTGRES_USER"),
			PostgresPassword: c.Getenv("POSTGRES_PASSWORD"),
		}
		for _, m := range c.Mounts {
			switch m.Type {
			case "volume":
				lc.Mounts = append(lc.Mounts, sandbox.Mount{Source: sandbox.Source{Volume: m.Name}, Destination: m.Destination})
			case "bind":
				lc.Mounts = append(lc.Mounts, sandbox.Mount{Source: sandbox.Source{Path: m.Source}, Destination: m.Destination})
			}
		}
		all = append(all, lc)
	}
	return all
}
