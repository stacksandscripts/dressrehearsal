package copier

import (
	"os"
	"path/filepath"
	"testing"
)

func cluster(t *testing.T, root, folder, id string) string {
	t.Helper()
	dir := filepath.Join(root, folder)
	must(t, os.MkdirAll(filepath.Join(dir, "global"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("16\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "global/pg_control"), []byte(id+"rest"), 0o600))
	return dir
}

func TestPostgresFolders(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	cluster(t, src, "15/data", "older---") // left over from an upgrade, so nothing uses it
	live := cluster(t, src, "16/data", "current-")
	must(t, os.WriteFile(filepath.Join(live, "postmaster.pid"),
		[]byte("1\n/var/lib/postgresql/16/data\n1798185508\n5433\n/run/postgresql\n*\n"), 0o600))

	r, err := Scan(src, dst, Options{})
	must(t, err)
	if len(r.Postgres) != 1 || len(r.Problems) != 0 {
		t.Fatalf("got %+v", r)
	}
	pg := r.Postgres[0]
	if pg.Folder != "16/data" || pg.ServerPath != "/var/lib/postgresql/16/data" || pg.Port != 5433 {
		t.Errorf("got %+v", pg)
	}

	must(t, Copy(src, dst, Options{LeaveEmpty: []string{pg.Folder}}))
	if !exists(filepath.Join(dst, "15/data/PG_VERSION")) {
		t.Error("didn't copy the unused folder")
	}
	left, err := os.ReadDir(filepath.Join(dst, "16/data"))
	if err != nil || len(left) != 0 {
		t.Errorf("the live folder should be there but empty: %v, %v", left, err)
	}

	cluster(t, dst, "16/data", "current-")
	must(t, SamePostgres(src, dst, "16/data"))
	cluster(t, dst, "16/data", "another-")
	if SamePostgres(src, dst, "16/data") == nil {
		t.Error("accepted a copy of another database")
	}
}

func TestPostgresNoteUnreadable(t *testing.T) {
	src := t.TempDir()
	dir := cluster(t, src, ".", "current-")
	must(t, os.WriteFile(filepath.Join(dir, "postmaster.pid"), []byte("1\n"), 0o600))
	if _, err := Scan(src, src, Options{}); err == nil {
		t.Error("accepted a server that can't be identified")
	}
}
