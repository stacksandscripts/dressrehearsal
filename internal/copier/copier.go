// Package copier copies one of the stack's live mounts. It runs inside a helper
// container, where the live data is mounted read-only and nothing else is
// reachable. It either makes a faithful copy or explains why it can't.
package copier

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// SingleFile is what a mount that is one file, not a folder, is called inside
// its copy.
const SingleFile = "file"

// Report describes a mount.
type Report struct {
	Bytes     int64    // size of everything that would be copied
	Files     int      // regular files, including databases
	Databases []string // SQLite files, relative to the mount
	Postgres  []Postgres
	Skipped   []string // sockets, pipes and devices, which can't be copied
	Problems  []string // reasons not to copy it

	DiskFree, DiskTotal int64 // on the disk that holds the copy
}

type entry struct {
	rel  string
	info fs.FileInfo
	stat *syscall.Stat_t
}

// databases that this version can't copy while they are in use, by a file or
// folder name that gives them away.
var unsupported = map[string]string{
	"ibdata1":          "a MySQL or MariaDB database",
	"mysql.ibd":        "a MySQL or MariaDB database",
	"aria_log_control": "a MySQL or MariaDB database",
	"WiredTiger":       "a MongoDB database",
	"dump.rdb":         "a Redis database",
	"appendonly.aof":   "a Redis database",
	"appendonlydir":    "a Redis database",
}

// Scan looks through the mount at src without copying anything. dst is only used
// to find out how much room there is.
func Scan(src, dst string, opt Options) (Report, error) {
	var r Report
	var err error
	if r.DiskFree, r.DiskTotal, err = Room(dst); err != nil {
		return r, err
	}
	entries, err := walk(src, opt)
	if err != nil {
		return r, err
	}
	for _, e := range entries {
		base := filepath.Base(e.rel)
		if what, bad := unsupported[base]; bad {
			r.Problems = append(r.Problems, fmt.Sprintf("holds %s (%s), which this version can't copy", what, e.rel))
		}
		if base == "PG_VERSION" && exists(filepath.Join(src, filepath.Dir(e.rel), "global", "pg_control")) {
			pg, inUse, err := readPostgres(src, filepath.Dir(e.rel))
			if err != nil {
				return r, err
			}
			// Without a server, it is just files that nobody is writing to.
			if inUse {
				r.Postgres = append(r.Postgres, pg)
			}
		}
		switch mode := e.info.Mode(); {
		case mode.IsRegular():
			r.Files++
			r.Bytes += e.info.Size()
			db, err := isSQLite(filepath.Join(src, e.rel))
			if opt.ignored(e.rel) && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return r, readError(e.rel, err)
			}
			if db && e.rel == "." {
				// Its companion files stay out of sight inside the live container.
				r.Problems = append(r.Problems, "is a SQLite database mounted as a single file, which can't be copied safely")
			} else if db {
				r.Databases = append(r.Databases, e.rel)
			}
		case mode.IsDir(), mode&fs.ModeSymlink != 0:
		default:
			r.Skipped = append(r.Skipped, e.rel)
		}
	}
	return r, nil
}

// SpecialFiles finds sockets, pipes and devices without opening any file.
func SpecialFiles(root string) ([]string, error) {
	entries, err := walk(root, Options{})
	var found []string
	for _, e := range entries {
		if !e.info.IsDir() && !e.info.Mode().IsRegular() && e.info.Mode()&fs.ModeSymlink == 0 {
			found = append(found, e.rel)
		}
	}
	return found, err
}

// Room returns the free space and the size of the disk that holds dir.
func Room(dir string) (free, total int64, err error) {
	var disk syscall.Statfs_t
	if err := syscall.Statfs(dir, &disk); err != nil {
		return 0, 0, fmt.Errorf("couldn't check the free space: %w", err)
	}
	return int64(disk.Bavail) * int64(disk.Bsize), int64(disk.Blocks) * int64(disk.Bsize), nil
}

// Options adjust a copy. Paths are relative to the mount.
type Options struct {
	LeaveEmpty []string // folders to create but not fill, because something else will
	Ignore     []string // files, or folders of files, that may change meanwhile
}

func (o Options) ignored(rel string) bool {
	return slices.ContainsFunc(o.Ignore, func(p string) bool {
		return p == "." || rel == p || strings.HasPrefix(rel, p+"/")
	})
}

// Copy copies the mount at src into the empty folder dst.
func Copy(src, dst string, opt Options) error {
	entries, err := walk(src, opt)
	if err != nil {
		return err
	}
	if len(entries) == 1 && !entries[0].info.IsDir() {
		e := entries[0]
		if !e.info.Mode().IsRegular() {
			return errors.New("is neither a file nor a folder")
		}
		if err := copyFile(src, filepath.Join(dst, SingleFile), e); err != nil {
			return err
		}
		if opt.ignored(".") {
			return nil
		}
		return unchanged(src, entries)
	}

	var files, databases []entry
	for _, e := range entries {
		if e.info.Mode().IsRegular() {
			db, err := isSQLite(filepath.Join(src, e.rel))
			if opt.ignored(e.rel) && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return readError(e.rel, err)
			}
			if db {
				databases = append(databases, e)
			} else {
				files = append(files, e)
			}
		}
	}
	// SQLite's companion files are part of the database, and its own backup
	// takes them into account.
	companions := map[string]bool{}
	for _, db := range databases {
		for _, suffix := range companionSuffixes {
			companions[db.rel+suffix] = true
		}
	}
	files = slices.DeleteFunc(files, func(e entry) bool { return companions[e.rel] })

	for _, e := range entries {
		if e.info.IsDir() && e.rel != "." {
			if err := os.Mkdir(filepath.Join(dst, e.rel), 0o700); err != nil {
				return err
			}
		}
	}

	// Databases come first. A file added after that is missing from both the
	// database and the copy, or is an extra file, rather than a missing one.
	for _, e := range databases {
		to := filepath.Join(dst, e.rel)
		if err := copySQLite(filepath.Join(src, e.rel), to); err != nil {
			return fmt.Errorf("SQLite database %s: %w", e.rel, err)
		}
		if err := setMetadata(filepath.Join(src, e.rel), to, e); err != nil {
			return err
		}
	}

	linked := map[[2]uint64]string{} // files with more than one name
	for _, e := range files {
		to := filepath.Join(dst, e.rel)
		if id := [2]uint64{uint64(e.stat.Dev), e.stat.Ino}; e.stat.Nlink > 1 {
			if first, ok := linked[id]; ok {
				if err := os.Link(first, to); err != nil {
					return err
				}
				continue
			}
			linked[id] = to
		}
		err := copyFile(filepath.Join(src, e.rel), to, e)
		if err != nil && opt.ignored(e.rel) && !exists(filepath.Join(src, e.rel)) {
			delete(linked, [2]uint64{uint64(e.stat.Dev), e.stat.Ino})
			err = os.RemoveAll(to)
		}
		if err != nil {
			return err
		}
	}
	for _, e := range entries {
		if e.info.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(filepath.Join(src, e.rel))
			if opt.ignored(e.rel) && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return readError(e.rel, err)
			}
			to := filepath.Join(dst, e.rel)
			if err := os.Symlink(target, to); err != nil {
				return err
			}
			if err := os.Lchown(to, int(e.stat.Uid), int(e.stat.Gid)); err != nil {
				return err
			}
		}
	}
	// Folders last, innermost first, because filling one changes its time.
	for _, e := range slices.Backward(entries) {
		if e.info.IsDir() {
			from := filepath.Join(src, e.rel)
			if opt.ignored(e.rel) && !exists(from) {
				continue
			}
			if err := setMetadata(from, filepath.Join(dst, e.rel), e); err != nil {
				return err
			}
		}
	}
	return unchanged(src, slices.DeleteFunc(files, func(e entry) bool { return opt.ignored(e.rel) }))
}

func walk(root string, opt Options) ([]entry, error) {
	var all []entry
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if opt.ignored(rel) && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return readError(rel, err)
		}
		info, err := d.Info()
		if opt.ignored(rel) && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return readError(rel, err)
		}
		all = append(all, entry{rel, info, info.Sys().(*syscall.Stat_t)})
		if d.IsDir() && slices.Contains(opt.LeaveEmpty, rel) {
			return fs.SkipDir
		}
		return nil
	})
	return all, err
}

func readError(rel string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return changedError([]string{rel})
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err // the full path only makes sense inside the helper
	}
	return fmt.Errorf("couldn't read %s: %w", rel, err)
}

func changedError(paths []string) error {
	const show = 3
	list := strings.Join(paths[:min(show, len(paths))], ", ")
	if n := len(paths) - show; n > 0 {
		list += fmt.Sprintf(" and %d more", n)
	}
	return fmt.Errorf("changed while being copied, so the copy may not be usable (%s)", list)
}

// unchanged checks that every file is still exactly as it was when the copy
// began. Checking them all at the end, not each one as it is copied, also
// catches databases this tool doesn't recognise that spread over many files.
func unchanged(src string, files []entry) error {
	var changed []string
	for _, e := range files {
		now, err := os.Lstat(filepath.Join(src, e.rel))
		if err != nil || !sameFile(e.stat, now.Sys().(*syscall.Stat_t)) {
			changed = append(changed, e.rel)
		}
	}
	if len(changed) > 0 {
		return changedError(changed)
	}
	return nil
}

func sameFile(a, b *syscall.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Size == b.Size && a.Mode == b.Mode &&
		a.Mtim == b.Mtim && a.Ctim == b.Ctim
}

func copyFile(from, to string, e entry) error {
	// Not following links or waiting on pipes, in case the file was swapped.
	in, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return readError(e.rel, err)
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return fmt.Errorf("couldn't copy %s: %w", e.rel, err)
	}
	if err := out.Close(); err != nil {
		return err
	}
	return setMetadata(from, to, e)
}

// setMetadata gives a copied file or folder the owner, permissions, extended
// attributes and time of the original. The owner goes first, because changing it
// clears special permission bits.
func setMetadata(from, to string, e entry) error {
	if err := os.Lchown(to, int(e.stat.Uid), int(e.stat.Gid)); err != nil {
		return err
	}
	if err := os.Chmod(to, e.info.Mode()); err != nil {
		return err
	}
	if err := copyAttributes(from, to); err != nil {
		return fmt.Errorf("couldn't copy the attributes of %s: %w", e.rel, err)
	}
	return os.Chtimes(to, time.Unix(e.stat.Atim.Unix()), time.Unix(e.stat.Mtim.Unix()))
}

func copyAttributes(from, to string) error {
	names, err := attribute(func(buf []byte) (int, error) { return syscall.Listxattr(from, buf) })
	if errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(string(names), "\x00") {
		// The rest belong to the system, and Docker sets its own.
		if !strings.HasPrefix(name, "user.") && !strings.HasPrefix(name, "system.posix_acl_") {
			continue
		}
		value, err := attribute(func(buf []byte) (int, error) { return syscall.Getxattr(from, name, buf) })
		if err != nil {
			return err
		}
		if err := syscall.Setxattr(to, name, value, 0); err != nil {
			return err
		}
	}
	return nil
}

func attribute(read func([]byte) (int, error)) ([]byte, error) {
	size, err := read(nil)
	if err != nil || size == 0 {
		return nil, err
	}
	buf := make([]byte, size)
	n, err := read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
