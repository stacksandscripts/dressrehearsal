package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/copier"
	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Source is live data to copy: a named volume, or a file or folder on the host.
type Source struct{ Volume, Path string }

func (s Source) String() string {
	if s.Volume != "" {
		return "volume " + s.Volume
	}
	return s.Path
}

// Container is a live container whose data is to be copied.
type Container struct {
	ID      string
	Image   string
	Running bool
	Mounts  []Mount

	// The login that Postgres was set up with, if it was given one.
	PostgresUser, PostgresPassword string
}

// Mount says where a container sees a source.
type Mount struct {
	Source      Source
	Destination string
}

// Copied says where the copy of a source ended up.
type Copied struct {
	Volume  string // Docker volume that holds it
	Subpath string // where in that volume, or empty for all of it
	Skipped bool   // it is a socket, pipe or device, and must not be mounted
}

// Copies is the result of copying a stack's data.
type Copies struct {
	Where    map[Source]Copied
	Bytes    int64
	Postgres []string // IDs of the live containers whose Postgres data was copied
	Taken    []Taken  // in the order they were made

	sqlite map[Source][]string // databases found in each source that has any
}

// Taken says when a source was copied.
type Taken struct {
	Source     Source
	Start, End time.Time
}

// CopyInput says what to copy.
type CopyInput struct {
	Sources    []Source
	Containers []Container         // the stack's live containers
	Ignore     map[Source][]string // paths in a source where files may change meanwhile
}

const (
	liveDir = "/live"
	copyDir = "/copy"

	// Always leave this much of the disk free, or a tenth if that is more. A full
	// disk would hurt the live stack.
	minimumFree = 5 << 30
)

// Copy copies the sources into new volumes. The live data is mounted read-only.
// Nothing is copied unless all of it can be, and there is room for it.
func (r *Run) Copy(ctx context.Context, in CopyInput) (*Copies, error) {
	result := &Copies{Where: map[Source]Copied{}, sqlite: map[Source][]string{}}
	groups, err := group(in.Sources, result.Where)
	if err != nil {
		return nil, err
	}

	var problems []error
	var free, total int64
	reports := map[Source]copier.Report{}
	for _, s := range groups {
		if s.Volume != "" {
			// Mounting a volume that doesn't exist would create it.
			if !r.HasVolume(ctx, s.Volume) {
				return nil, fmt.Errorf("couldn't find %s", s)
			}
		}
		volume, err := r.Volume(ctx)
		if err != nil {
			return nil, err
		}
		c := result.Where[s]
		c.Volume = volume
		result.Where[s] = c

		report, err := r.onData(ctx, cmdScan, s, volume, copier.Options{Ignore: ignored(in.Ignore, s)})
		if err != nil {
			problems = append(problems, err)
			continue
		}
		for _, p := range report.Problems {
			problems = append(problems, fmt.Errorf("%s %s", s, p))
		}
		for _, pg := range report.Postgres {
			if len(serving(in.Containers, s, pg)) == 0 {
				problems = append(problems, fmt.Errorf("%s holds a Postgres database that is in use, but not by a running container of this stack", s))
			}
		}
		reports[s] = report
		if len(report.Databases) > 0 {
			result.sqlite[s] = report.Databases
		}
		result.Bytes += report.Bytes
		free, total = report.DiskFree, report.DiskTotal
	}
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	if len(groups) > 0 {
		if err := enoughRoom(result.Bytes, free, total); err != nil {
			return nil, err
		}
	}
	// Databases come first, so that files they refer to are there when those are
	// copied afterwards.
	slices.SortStableFunc(groups, func(a, b Source) int {
		return cmp.Compare(kind(reports[a]), kind(reports[b]))
	})
	for _, s := range groups {
		start := time.Now()
		volume := result.Where[s].Volume
		opt := copier.Options{Ignore: ignored(in.Ignore, s)}
		for _, pg := range reports[s].Postgres {
			opt.LeaveEmpty = append(opt.LeaveEmpty, pg.Folder)
		}
		if _, err := r.onData(ctx, cmdCopy, s, volume, opt); err != nil {
			return nil, err
		}
		for _, pg := range reports[s].Postgres {
			server, err := r.copyPostgres(ctx, serving(in.Containers, s, pg), pg, volume)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s, err)
			}
			result.Postgres = append(result.Postgres, server)
			if _, err := r.onData(ctx, cmdSame, s, volume, pg.Folder); err != nil {
				return nil, err
			}
		}
		result.Taken = append(result.Taken, Taken{s, start, time.Now()})
	}
	// Sources that sit inside another one share its copy.
	for s, c := range result.Where {
		if c.Volume == "" && !c.Skipped {
			for _, g := range groups {
				if rel, ok := inside(s.Path, g.Path); ok {
					result.Where[s] = Copied{Volume: result.Where[g].Volume, Subpath: rel}
				}
			}
		}
	}
	return result, nil
}

// HasVolume reports whether a volume exists.
func (r *Run) HasVolume(ctx context.Context, name string) bool {
	_, _, err := r.d.Run(ctx, "volume", "inspect", name)
	return err == nil
}

// ignored gathers the paths to ignore in s, including those that were given for
// a folder inside it.
func ignored(all map[Source][]string, s Source) []string {
	var paths []string
	for from, list := range all {
		prefix, ok := ".", from == s
		if !ok && s.Volume == "" {
			prefix, ok = inside(from.Path, s.Path)
		}
		if ok {
			for _, p := range list {
				paths = append(paths, filepath.Join(prefix, p))
			}
		}
	}
	return paths
}

// Tables lists the tables that have rows in every copied SQLite database. The
// copy's containers must be stopped.
func (r *Run) Tables(ctx context.Context, c *Copies) (map[string]bool, error) {
	all := map[string]bool{}
	for s, databases := range c.sqlite {
		res, err := r.onVolume(ctx, s, c.Where[s].Volume, nil, cmdTables, databases)
		if err != nil {
			return nil, err
		}
		for db, tables := range res.Tables {
			for _, t := range tables {
				all[fmt.Sprintf("%s in %s (%s)", t, db, s)] = true
			}
		}
	}
	return all, nil
}

// CheckReadOnly makes sure a folder is safe to mount into the copy as it is. A
// socket in it would be a way to talk to whatever live program owns it.
func (r *Run) CheckReadOnly(ctx context.Context, path string) error {
	res, err := r.onVolume(ctx, Source{Path: path}, "", []string{"--mount", liveMount(Source{Path: path})}, cmdSpecial, nil)
	if err != nil {
		return err
	}
	if len(res.Report.Skipped) > 0 {
		return fmt.Errorf("%s can't be shared with the copy, because it holds a socket or device (%s)", path, res.Report.Skipped[0])
	}
	return nil
}

func kind(r copier.Report) int {
	switch {
	case len(r.Postgres) > 0:
		return 0
	case len(r.Databases) > 0:
		return 1
	}
	return 2
}

// group picks out the sources that need a copy of their own, and records what is
// already known about the rest. A folder inside another source isn't copied
// again, because services that share files must still share them in the copy.
func group(sources []Source, where map[Source]Copied) ([]Source, error) {
	var groups, paths []Source
	for _, s := range sources {
		if _, seen := where[s]; seen {
			continue
		}
		where[s] = Copied{}
		if s.Volume != "" {
			groups = append(groups, s)
			continue
		}
		info, err := os.Stat(s.Path)
		switch {
		case err != nil:
			return nil, fmt.Errorf("couldn't read %s, which the stack uses", s.Path)
		case info.IsDir():
			paths = append(paths, s)
		case info.Mode().IsRegular():
			where[s] = Copied{Subpath: copier.SingleFile}
			paths = append(paths, s)
		default:
			where[s] = Copied{Skipped: true}
		}
	}
	for _, s := range paths {
		if !slices.ContainsFunc(paths, func(o Source) bool {
			_, ok := inside(s.Path, o.Path)
			return ok && o != s
		}) {
			groups = append(groups, s)
		} else {
			where[s] = Copied{}
		}
	}
	return groups, nil
}

func inside(path, dir string) (string, bool) {
	if path == "" || dir == "" {
		return "", false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

func enoughRoom(need, free, total int64) error {
	keep := max(total/10, minimumFree)
	if free-need >= keep {
		return nil
	}
	return fmt.Errorf("not enough disk space: the copy needs %s, and only %s is free (%s has to stay free for the live stack)",
		Size(need), Size(free), Size(keep))
}

// Size formats a number of bytes for people.
func Size(n int64) string {
	const units = "KMGTPE"
	if n < 1000 {
		return fmt.Sprintf("%d bytes", n)
	}
	f, i := float64(n)/1000, 0
	for f >= 999.95 && i < len(units)-1 {
		f, i = f/1000, i+1
	}
	return fmt.Sprintf("%.1f %cB", f, units[i])
}

// helperResult is what the helper commands print.
type helperResult struct {
	Report copier.Report
	Tables map[string][]string
	Pages  map[string]int
	Error  string
}

// onData runs a helper command with live data and the volume for its copy.
func (r *Run) onData(ctx context.Context, command string, s Source, volume string, arg any) (copier.Report, error) {
	res, err := r.onVolume(ctx, s, volume, []string{"--mount", liveMount(s)}, command, arg)
	return res.Report, err
}

func liveMount(s Source) string {
	if s.Volume != "" {
		return mountFlag([]string{"type=volume", "src=" + s.Volume, "dst=" + liveDir, "readonly", "volume-nocopy"})
	}
	return mountFlag([]string{"type=bind", "src=" + s.Path, "dst=" + liveDir, "readonly"})
}

// onVolume runs a helper command with one of the run's own volumes. s is only
// used to describe it, because people don't know the volume's name.
func (r *Run) onVolume(ctx context.Context, s Source, volume string, flags []string, command string, arg any) (helperResult, error) {
	encoded, err := json.Marshal(arg)
	if err != nil {
		return helperResult{}, err
	}
	flags = append([]string{
		"--rm",
		// Reading everyone's files and giving the copies the same owners takes
		// root, with only the abilities that needs.
		"--user", "0:0",
		"--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER", "--cap-add", "FSETID",
		"--memory", "1g", "--cpu-shares", "128",
	}, flags...)
	if volume != "" {
		flags = append(flags, "--mount", mountFlag([]string{"type=volume", "src=" + volume, "dst=" + copyDir, "volume-nocopy"}))
	}
	out, stderr, err := r.d.Run(ctx, r.container("none", flags, command, string(encoded))...)
	var res helperResult
	if json.Unmarshal(out, &res) != nil {
		if err == nil {
			err = errors.New("it gave no answer")
		}
		return res, docker.Error(fmt.Sprintf("the helper for %s failed", s), err, stderr)
	}
	if res.Error != "" {
		return res, fmt.Errorf("%s: %s", s, res.Error)
	}
	return res, err
}

// mountFlag builds a --mount value, which is one line of CSV, so that commas and
// quotes in a path are kept.
func mountFlag(fields []string) string {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	w.Write(fields)
	w.Flush()
	return strings.TrimSuffix(b.String(), "\n")
}
