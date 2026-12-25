package copier

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func database(t *testing.T, path, mode string) *sql.DB {
	t.Helper()
	db, err := open(path, "mode=rwc&_pragma=journal_mode("+mode+")")
	must(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)")
	must(t, err)
	return db
}

func count(t *testing.T, path string) int {
	t.Helper()
	db, err := open(path, "mode=ro")
	must(t, err)
	defer db.Close()
	var n int
	must(t, db.QueryRow("SELECT count(*) FROM t").Scan(&n))
	return n
}

func TestCopyKeepsEverything(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	at := func(name string) string { return filepath.Join(src, name) }
	must(t, os.MkdirAll(at("dir/deep"), 0o750))
	must(t, os.WriteFile(at("dir/deep/run"), []byte("hello"), 0o600))
	must(t, os.Chmod(at("dir/deep/run"), 0o751|os.ModeSetgid))
	must(t, os.Link(at("dir/deep/run"), at("dir/same")))
	must(t, os.Symlink("/nowhere/at/all", at("link")))
	must(t, syscall.Mkfifo(at("pipe"), 0o600))
	must(t, os.Mkdir(at("locked"), 0o500))
	hasAttr := syscall.Setxattr(at("dir/same"), "user.note", []byte("kept"), 0) == nil
	old := time.Date(2020, 1, 2, 3, 4, 5, 6000, time.UTC)
	must(t, os.Chtimes(at("dir/deep/run"), old, old))
	must(t, os.Chtimes(at("dir"), old, old))

	r, err := Scan(src, dst, Options{})
	must(t, err)
	if r.Files != 2 || r.Bytes != 10 || len(r.Problems) != 0 || len(r.Skipped) != 1 || r.DiskFree <= 0 {
		t.Errorf("scan: %+v", r)
	}
	must(t, Copy(src, dst, Options{}))

	for _, name := range []string{".", "dir", "dir/deep", "dir/deep/run", "dir/same", "locked"} {
		a, err := os.Lstat(at(name))
		must(t, err)
		b, err := os.Lstat(filepath.Join(dst, name))
		must(t, err)
		as, bs := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
		if a.Mode() != b.Mode() || !a.ModTime().Equal(b.ModTime()) || as.Uid != bs.Uid || as.Gid != bs.Gid {
			t.Errorf("%s: %v %v became %v %v", name, a.Mode(), a.ModTime(), b.Mode(), b.ModTime())
		}
	}
	a, _ := os.Stat(filepath.Join(dst, "dir/same"))
	b, _ := os.Stat(filepath.Join(dst, "dir/deep/run"))
	if !os.SameFile(a, b) {
		t.Error("two names for one file became two files")
	}
	if target, _ := os.Readlink(filepath.Join(dst, "link")); target != "/nowhere/at/all" {
		t.Errorf("link points to %q", target)
	}
	if exists(filepath.Join(dst, "pipe")) {
		t.Error("copied a pipe")
	}
	if hasAttr {
		value := make([]byte, 10)
		n, _ := syscall.Getxattr(filepath.Join(dst, "dir/same"), "user.note", value)
		if n < 0 || string(value[:max(n, 0)]) != "kept" {
			t.Error("lost an extended attribute")
		}
	}
}

func TestUnchanged(t *testing.T) {
	for name, edit := range map[string]func(path string) error{
		"written":  func(p string) error { return os.WriteFile(p, []byte("other"), 0o600) },
		"replaced": func(p string) error { os.Remove(p); return os.WriteFile(p, []byte("first"), 0o600) },
		"deleted":  os.Remove,
	} {
		src := t.TempDir()
		must(t, os.WriteFile(filepath.Join(src, "f"), []byte("first"), 0o600))
		files, err := walk(filepath.Join(src, "f"), Options{})
		must(t, err)
		must(t, unchanged(filepath.Join(src, "f"), files))
		time.Sleep(20 * time.Millisecond) // longer than the clock files are stamped with
		must(t, edit(filepath.Join(src, "f")))
		if err := unchanged(filepath.Join(src, "f"), files); err == nil || !strings.Contains(err.Error(), "changed while") {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestSQLiteIncludesRecentWrites(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	db := database(t, filepath.Join(src, "a?b #1%.db"), "wal") // awkward in a URL
	_, err := db.Exec("INSERT INTO t(v) VALUES ('only in the -wal file so far')")
	must(t, err)
	if !exists(filepath.Join(src, "a?b #1%.db-wal")) {
		t.Fatal("the test needs a -wal file")
	}
	must(t, Copy(src, dst, Options{}))
	names, err := os.ReadDir(dst)
	must(t, err)
	if len(names) != 1 {
		t.Errorf("copied companion files too: %v", names)
	}
	if n := count(t, filepath.Join(dst, "a?b #1%.db")); n != 1 {
		t.Errorf("copy has %d rows, want 1", n)
	}
}

// A database in the older journal mode, written to while it is copied. Every
// write adds one row to each of two tables, so a copy that mixes two moments
// shows up as a difference.
func TestSQLiteUnderWrites(t *testing.T) {
	for _, mode := range []string{"wal", "delete"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			db := database(t, filepath.Join(src, "app.db"), mode)
			_, err := db.Exec(`CREATE TABLE u(id INTEGER PRIMARY KEY, v TEXT);
				WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 20000)
				INSERT INTO t(v) SELECT hex(randomblob(400)) FROM n;
				INSERT INTO u(id, v) SELECT id, '' FROM t`)
			must(t, err)

			stop := make(chan struct{})
			var wg sync.WaitGroup
			var writeErr error
			wg.Go(func() {
				for writeErr == nil {
					select {
					case <-stop:
						return
					case <-time.After(100 * time.Millisecond):
						_, writeErr = db.Exec("BEGIN; INSERT INTO t(v) VALUES ('x'); INSERT INTO u(v) VALUES ('x'); COMMIT")
					}
				}
			})
			copyErr := copySQLite(filepath.Join(src, "app.db"), filepath.Join(dst, "app.db"))
			close(stop)
			wg.Wait()
			if writeErr != nil {
				t.Errorf("copying got in the live app's way: %v", writeErr)
			}
			if copyErr != nil {
				// Giving up is allowed in this mode. A wrong copy isn't.
				if mode == "wal" || !strings.Contains(copyErr.Error(), "too often") {
					t.Fatal(copyErr)
				}
				t.Log(copyErr)
				return
			}
			cp, err := open(filepath.Join(dst, "app.db"), "mode=ro")
			must(t, err)
			defer cp.Close()
			var a, b int
			must(t, cp.QueryRow("SELECT (SELECT count(*) FROM t), (SELECT count(*) FROM u)").Scan(&a, &b))
			if a != b || a < 20000 {
				t.Errorf("the copy mixes two moments: %d and %d rows", a, b)
			}
		})
	}
}

// Giving up on a busy database must be reported as such. Between writes it can
// look idle, which must not send it down the path for unused databases.
func TestSQLiteTooBusy(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "app.db")
	db := database(t, path, "delete")
	_, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 12000)
		INSERT INTO t(v) SELECT hex(randomblob(400)) FROM n`)
	must(t, err)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(pause * 3 / 4):
				db.Exec("INSERT INTO t(v) VALUES ('x')")
			}
		}
	})
	err = copySQLite(path, filepath.Join(dst, "app.db"))
	close(stop)
	wg.Wait()
	if err == nil || !strings.Contains(err.Error(), "too often") {
		t.Errorf("got %v", err)
	}
}

func TestSQLiteDamaged(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	path := filepath.Join(src, "app.db")
	db := database(t, path, "delete")
	_, err := db.Exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500) INSERT INTO t(v) SELECT hex(randomblob(100)) FROM n")
	must(t, err)
	must(t, db.Close())
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteAt(make([]byte, 6000), 9000)
	must(t, err)
	must(t, f.Close())
	if err := Copy(src, dst, Options{}); err == nil || !strings.Contains(err.Error(), "app.db") {
		t.Errorf("accepted a damaged database: %v", err)
	}
}

func TestScanFindsDatabases(t *testing.T) {
	src := t.TempDir()
	database(t, filepath.Join(src, "app.db"), "delete")
	r, err := Scan(src, src, Options{})
	must(t, err)
	if len(r.Databases) != 1 || r.Databases[0] != "app.db" || len(r.Problems) != 0 {
		t.Errorf("got %+v", r)
	}
	r, err = Scan(filepath.Join(src, "app.db"), src, Options{})
	must(t, err)
	if len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "single file") {
		t.Errorf("a database mounted by itself: %+v", r)
	}
}

func TestIgnoredFilesMayChange(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	must(t, os.Mkdir(filepath.Join(src, "logs"), 0o755))
	must(t, os.WriteFile(filepath.Join(src, "data"), []byte("x"), 0o600))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				name := filepath.Join(src, "logs", strconv.Itoa(i%50))
				os.WriteFile(name, []byte(strconv.Itoa(i)), 0o600)
				os.Remove(filepath.Join(src, "logs", strconv.Itoa((i+25)%50)))
			}
		}
	})
	defer func() { close(stop); wg.Wait() }()
	for i := range 20 {
		to := filepath.Join(dst, strconv.Itoa(i))
		must(t, os.Mkdir(to, 0o755))
		_, err := Scan(src, to, Options{Ignore: []string{"logs"}})
		must(t, err)
		must(t, Copy(src, to, Options{Ignore: []string{"logs"}}))
	}
	if (Options{Ignore: []string{"log"}}).ignored("logs/a") {
		t.Error("a name that only starts the same was ignored")
	}
}
