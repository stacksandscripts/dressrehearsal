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
	Where map[Source]Copied
	Bytes int64
}

const (
	liveDir = "/live"
	copyDir = "/copy"

	// Always leave this much of the disk free, or a tenth if that is more. A full
	// disk would hurt the live stack.
	minimumFree = 5 << 30
)

// Copy copies everything the containers store into new volumes. The live data is
// mounted read-only. Nothing is copied unless all of it can be, and there is room
// for it.
func (r *Run) Copy(ctx context.Context, containers []Container) (*Copies, error) {
	result := &Copies{Where: map[Source]Copied{}}
	var sources []Source
	for _, c := range containers {
		for _, m := range c.Mounts {
			sources = append(sources, m.Source)
		}
	}
	groups, err := group(sources, result.Where)
	if err != nil {
		return nil, err
	}

	var problems []error
	var free, total int64
	reports := map[Source]copier.Report{}
	for i, s := range groups {
		if s.Volume != "" {
			// Mounting a volume that doesn't exist would create it.
			if _, stderr, err := r.d.Run(ctx, "volume", "inspect", s.Volume); err != nil {
				return nil, docker.Error("couldn't find "+s.String(), err, stderr)
			}
		}
		volume := fmt.Sprintf("dressrehearsal-%s-%d", r.ID, i)
		if _, stderr, err := r.d.Run(ctx, slices.Concat([]string{"volume", "create"}, r.labels, []string{volume})...); err != nil {
			return nil, docker.Error("couldn't create a volume", err, stderr)
		}
		c := result.Where[s]
		c.Volume = volume
		result.Where[s] = c

		report, err := r.onData(ctx, cmdScan, s, volume)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		for _, p := range report.Problems {
			problems = append(problems, fmt.Errorf("%s %s", s, p))
		}
		for _, pg := range report.Postgres {
			if len(serving(containers, s, pg)) == 0 {
				problems = append(problems, fmt.Errorf("%s holds a Postgres database that is in use, but not by a running container of this stack", s))
			}
		}
		reports[s] = report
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
		volume := result.Where[s].Volume
		var served []string
		for _, pg := range reports[s].Postgres {
			served = append(served, pg.Folder)
		}
		if _, err := r.onData(ctx, cmdCopy, s, volume, served...); err != nil {
			return nil, err
		}
		for _, pg := range reports[s].Postgres {
			if err := r.copyPostgres(ctx, serving(containers, s, pg), pg, volume); err != nil {
				return nil, fmt.Errorf("%s: %w", s, err)
			}
			if _, err := r.onData(ctx, cmdSame, s, volume, pg.Folder); err != nil {
				return nil, err
			}
		}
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

// helperResult is what the copying commands print.
type helperResult struct {
	Report copier.Report
	Error  string
}

func (r *Run) onData(ctx context.Context, command string, s Source, volume string, args ...string) (copier.Report, error) {
	live := []string{"type=bind", "src=" + s.Path, "dst=" + liveDir, "readonly"}
	if s.Volume != "" {
		live = []string{"type=volume", "src=" + s.Volume, "dst=" + liveDir, "readonly", "volume-nocopy"}
	}
	flags := []string{
		"--rm", "--mount", mountFlag(live),
		"--mount", mountFlag([]string{"type=volume", "src=" + volume, "dst=" + copyDir, "volume-nocopy"}),
		// Reading everyone's files and giving the copies the same owners takes
		// root, with only the abilities that needs.
		"--user", "0:0",
		"--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER", "--cap-add", "FSETID",
		"--memory", "1g", "--cpu-shares", "128",
	}
	out, stderr, err := r.d.Run(ctx, r.container("none", flags, append([]string{command}, args...)...)...)
	var res helperResult
	if json.Unmarshal(out, &res) != nil {
		if err == nil {
			err = errors.New("it gave no answer")
		}
		return res.Report, docker.Error(fmt.Sprintf("the helper that copies %s failed", s), err, stderr)
	}
	if res.Error != "" {
		return res.Report, fmt.Errorf("%s: %s", s, res.Error)
	}
	return res.Report, err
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
