//go:build integration

package sandbox

import (
	"cmp"
	"context"
	"database/sql"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// testWriter makes the test program write to a database without a break, the
// way a live app would.
const testWriter = "__test_writer"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == testWriter {
		db, err := sql.Open("sqlite", "file:/data/busy.db?_pragma=journal_mode(wal)")
		if err == nil {
			_, err = db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)")
		}
		for err == nil {
			_, err = db.Exec("INSERT INTO t(v) VALUES (hex(randomblob(500)))")
		}
		log.Fatal(err)
	}
	if code, handled := Internal(os.Args[1:], os.Stdin, os.Stdout); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func start(t *testing.T) *Run {
	t.Helper()
	r, err := Start(t.Context(), docker.CLI{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(t.Context()); err != nil {
			t.Error(err)
		}
	})
	return r
}

func TestIsolatedNetworks(t *testing.T) {
	got, err := start(t).Networks(t.Context(), []string{"back", "front"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["back"] == got["front"] {
		t.Errorf("got %v", got)
	}
}

// The probe is only worth something if it notices networks that leak.
func TestProbeNoticesLeaks(t *testing.T) {
	for name, options := range map[string][]string{
		"ordinary network": nil,
		"internal only":    {"--internal"},
	} {
		if _, err := start(t).networks(t.Context(), []string{name}, options); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// The set-up check caught those. Skip it to test the probe by itself.
	for name, tc := range map[string]struct {
		options []string
		want    string
	}{
		"ordinary network": {nil, "not isolated"},
		"internal only":    {[]string{"--internal"}, "reached this machine"},
	} {
		if err := probeOnly(t, tc.options); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

func probeOnly(t *testing.T, options []string) error {
	t.Helper()
	r := start(t)
	outside, err := r.outside(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const name = "dressrehearsal-test-leaky"
	if err := r.createNetwork(t.Context(), name, options); err != nil {
		t.Fatal(err)
	}
	defer r.Close(t.Context())
	host, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	info, local, err := r.inspectNetwork(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return r.probe(t.Context(), name, info, local, outside, strconv.Itoa(host.Addr().(*net.TCPAddr).Port))
}

func TestSweepLeavesActiveRunsAlone(t *testing.T) {
	r := start(t)
	_, active, err := Sweep(t.Context(), docker.CLI{})
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0] != r.ID {
		t.Errorf("active = %v, want %s", active, r.ID)
	}
	// The same run, seen after its owner has died.
	id := "00000000beef"
	docker := docker.CLI{}
	docker.Run(t.Context(), "network", "create", "--internal", "--label", labelRun+"="+id, "--label", labelOwner+"=old-boot/x/1/1", "dr-test-stale")
	docker.Run(t.Context(), "volume", "create", "--label", labelRun+"="+id, "--label", labelOwner+"=old-boot/x/1/1", "dr-test-stale")
	cleaned, active, err := Sweep(t.Context(), docker)
	if err != nil || len(cleaned) != 1 || cleaned[0] != id || len(active) != 1 {
		t.Errorf("cleaned %v, active %v, %v", cleaned, active, err)
	}
	if out, _, _ := docker.Run(t.Context(), "volume", "ls", "--quiet", "--filter", "label="+labelRun+"="+id); len(out) > 0 {
		t.Errorf("left volume %s", out)
	}
}

// sh runs a shell command in a throwaway container.
func sh(t *testing.T, script string, mounts ...string) string {
	t.Helper()
	args := []string{"run", "--rm", "--network", "none"}
	for _, m := range mounts {
		args = append(args, "--mount", m)
	}
	out, stderr, err := docker.CLI{}.Run(t.Context(), append(args, "alpine:3", "sh", "-ec", script)...)
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, stderr)
	}
	return strings.TrimSpace(string(out))
}

func liveVolume(t *testing.T, name string) Source {
	t.Helper()
	run := func(args ...string) {
		if _, stderr, err := (docker.CLI{}).Run(context.Background(), args...); err != nil {
			t.Errorf("docker %v: %s", args, stderr)
		}
	}
	run("volume", "create", name)
	t.Cleanup(func() { run("volume", "rm", "--force", name) })
	return Source{Volume: name}
}

func using(sources ...Source) []Container {
	var c Container
	for _, s := range sources {
		c.Mounts = append(c.Mounts, Mount{Source: s, Destination: "/data"})
	}
	return []Container{c}
}

func TestCopyData(t *testing.T) {
	busy := liveVolume(t, "dr-test-busy")
	idle := liveVolume(t, "dr-test-idle")
	r := start(t)

	// A database in constant use.
	out, stderr, err := r.d.Run(t.Context(), r.container("none", []string{"--detach", "--user", "0:0",
		"--mount", "type=volume,src=dr-test-busy,dst=/data"}, testWriter)...)
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	writer := strings.TrimSpace(string(out))

	// Folders on the host: one inside another, a single file, a socket, and a
	// name that is awkward for command lines.
	dir := t.TempDir()
	outer := filepath.Join(dir, `odd, "name"`)
	inner := filepath.Join(outer, "inner")
	single := filepath.Join(dir, "app.conf")
	socket := filepath.Join(dir, "sock")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{filepath.Join(inner, "f"): "shared", single: "setting"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	for stop := time.Now().Add(20 * time.Second); sh(t, "[ -s /b/busy.db ] && echo yes || true", "type=volume,src=dr-test-busy,dst=/b,readonly") == ""; {
		if time.Now().After(stop) {
			t.Fatal("the writer never started")
		}
	}

	got, err := r.Copy(t.Context(), using(busy, Source{Path: outer}, Source{Path: inner}, Source{Path: single}, Source{Path: socket}, busy))
	if err != nil {
		t.Fatal(err)
	}
	if state, _, _ := r.d.Run(t.Context(), "container", "inspect", writer, "--format", "{{.State.Running}}"); strings.TrimSpace(string(state)) != "true" {
		logs, stderr, _ := r.d.Run(t.Context(), "logs", writer)
		t.Errorf("copying disturbed the live app: %s%s", logs, stderr)
	}
	if !got.Where[Source{Path: socket}].Skipped {
		t.Error("the socket wasn't skipped")
	}
	if a, b := got.Where[Source{Path: outer}], got.Where[Source{Path: inner}]; a.Volume != b.Volume || b.Subpath != "inner" {
		t.Errorf("folders that share files no longer do: %+v, %+v", a, b)
	}
	mount := func(s Source) string {
		c := got.Where[s]
		if c.Subpath == "" {
			return "type=volume,dst=/c,src=" + c.Volume
		}
		return "type=volume,dst=/c,src=" + c.Volume + ",volume-subpath=" + c.Subpath
	}
	if text := sh(t, "cat /c", mount(Source{Path: single})); text != "setting" {
		t.Errorf("single file: %q", text)
	}
	if text := sh(t, "cat /c/f", mount(Source{Path: inner})); text != "shared" {
		t.Errorf("nested folder: %q", text)
	}
	if files := sh(t, "ls /c", mount(busy)); files != "busy.db" {
		t.Errorf("copy of the busy database has %q", files)
	}

	// The copy is still in WAL mode, and nothing has it open. That can't be opened
	// from a read-only mount in the usual way, so copy it again as if it were live.
	sh(t, "cp -a /from/. /to/", "type=volume,readonly,dst=/from,src="+got.Where[busy].Volume, "type=volume,dst=/to,src=dr-test-idle")
	before := sh(t, "cd /d && stat . * && sha256sum *", "type=volume,readonly,dst=/d,src=dr-test-idle")
	r2 := start(t)
	if _, err := r2.Copy(t.Context(), using(idle)); err != nil {
		t.Errorf("idle database: %v", err)
	}
	if after := sh(t, "cd /d && stat . * && sha256sum *", "type=volume,readonly,dst=/d,src=dr-test-idle"); after != before {
		t.Errorf("copying changed the live data\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestCopyRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ script, want string }{
		"redis":    {"touch dump.rdb", "holds a Redis database"},
		"mysql":    {"mkdir db; touch db/ibdata1", "holds a MySQL or MariaDB database"},
		"postgres": {"mkdir global; touch PG_VERSION global/pg_control; printf '1\\n/d\\n0\\n5432\\n' > postmaster.pid", "not by a running container"},
		"damaged":  {"{ printf 'SQLite format 3\\0'; head -c 9000 /dev/urandom; } > app.db", "SQLite database app.db"},
	} {
		t.Run(name, func(t *testing.T) {
			s := liveVolume(t, "dr-test-"+name)
			sh(t, "cd /d; "+tc.script, "type=volume,dst=/d,src="+s.Volume)
			_, err := start(t).Copy(t.Context(), using(s))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want something about %q", err, tc.want)
			}
		})
	}
	if _, err := start(t).Copy(t.Context(), using(Source{Volume: "dr-test-missing"})); err == nil {
		t.Error("a missing volume was accepted")
	}
	if out, _, _ := (docker.CLI{}).Run(t.Context(), "volume", "ls", "--quiet", "--filter", "name=dr-test-missing"); len(out) > 0 {
		t.Error("a missing volume was created")
	}
}

func TestCopyPostgres(t *testing.T) {
	const image = "postgres:16-alpine"
	for name, tc := range map[string]struct {
		env    []string
		folder string // where the data is inside the volume
		user   string
	}{
		"defaults": {[]string{"POSTGRES_HOST_AUTH_METHOD=trust"}, ".", ""},
		"password": {[]string{"POSTGRES_USER=app", "POSTGRES_PASSWORD=s3 cret'\"$", "POSTGRES_INITDB_ARGS=--auth=scram-sha-256",
			"PGDATA=/var/lib/postgresql/data/pgdata", "PGPORT=5544"}, "pgdata", "app"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := docker.CLI{}
			s := liveVolume(t, "dr-test-pg-"+name)
			args := []string{"run", "--detach", "--mount", "type=volume,src=" + s.Volume + ",dst=/var/lib/postgresql/data"}
			var password string
			for _, e := range tc.env {
				args = append(args, "--env", e)
				if v, ok := strings.CutPrefix(e, "POSTGRES_PASSWORD="); ok {
					password = v
				}
			}
			out, stderr, err := d.Run(t.Context(), append(args, image)...)
			if err != nil {
				t.Fatalf("%v: %s", err, stderr)
			}
			id := strings.TrimSpace(string(out))
			t.Cleanup(func() { d.Run(context.Background(), "rm", "--force", "--volumes", id) })

			db := cmp.Or(tc.user, "postgres")
			psql := func(container, sql string) (string, error) {
				out, stderr, err := d.Run(t.Context(), "exec", "--env", "PGPASSWORD="+password, container,
					"psql", "--no-psqlrc", "-v", "ON_ERROR_STOP=1", "-U", db, "-Atc", sql)
				if err != nil {
					err = docker.Error("psql", err, stderr)
				}
				return strings.TrimSpace(string(out)), err
			}
			ready := func(container string) {
				t.Helper()
				for stop := time.Now().Add(40 * time.Second); ; time.Sleep(200 * time.Millisecond) {
					// The image runs a temporary server first, which doesn't accept
					// network connections.
					_, _, err := d.Run(t.Context(), "exec", container, "pg_isready", "--quiet", "--host", "127.0.0.1")
					if err == nil {
						return
					}
					if time.Now().After(stop) {
						logs, stderr, _ := d.Run(t.Context(), "logs", "--tail", "5", container)
						t.Fatalf("Postgres never started: %s%s", logs, stderr)
					}
				}
			}
			ready(id)
			if _, err := psql(id, "CREATE TABLE a(i serial, v text); CREATE TABLE b(i serial, v text); INSERT INTO a(v) SELECT repeat('x', 500) FROM generate_series(1, 50000); INSERT INTO b(v) SELECT '' FROM a"); err != nil {
				t.Fatal(err)
			}
			// Each write adds a row to both tables, so a copy that mixes two moments
			// would show up as a difference.
			_, stderr, err = d.Run(t.Context(), "exec", "--detach", "--env", "PGPASSWORD="+password, id, "sh", "-c",
				"while echo 'BEGIN; INSERT INTO a(v) VALUES (1); INSERT INTO b(v) VALUES (1); COMMIT;'; do :; done | psql --quiet -U "+db)
			if err != nil {
				t.Fatalf("%v: %s", err, stderr)
			}

			live := Container{ID: id, Image: image, Running: true, PostgresUser: tc.user, PostgresPassword: password,
				Mounts: []Mount{{Source: s, Destination: "/var/lib/postgresql/data"}}}
			r := start(t)
			got, err := r.Copy(t.Context(), []Container{live})
			if err != nil {
				t.Fatal(err)
			}
			if n, err := psql(id, "SELECT count(*) FROM pg_replication_slots"); err != nil || n != "0" {
				t.Errorf("left something on the live server: %q, %v", n, err)
			}

			// The copy has to work on the same version, and fail on the next one the
			// way the live data would.
			on := func(image string) string {
				out, stderr, err := d.Run(t.Context(), append(slices.Concat([]string{"run", "--detach", "--network", "none"}, r.labels),
					"--env", "PGDATA=/var/lib/postgresql/data/"+tc.folder,
					"--mount", "type=volume,src="+got.Where[s].Volume+",dst=/var/lib/postgresql/data", image)...)
				if err != nil {
					t.Fatalf("%v: %s", err, stderr)
				}
				return strings.TrimSpace(string(out))
			}
			next := on("postgres:17-alpine")
			d.Run(t.Context(), "wait", next)
			if logs, stderr, _ := d.Run(t.Context(), "logs", next); !strings.Contains(string(logs)+string(stderr), "incompatible with server") {
				t.Errorf("Postgres 17 didn't reject the copy:\n%s%s", logs, stderr)
			}
			same := on(image)
			ready(same)
			counts, err := psql(same, "SELECT (SELECT count(*) FROM a), (SELECT count(*) FROM b)")
			a, b, _ := strings.Cut(counts, "|")
			if err != nil || a != b || len(a) < 5 {
				t.Errorf("the copy has %s rows, %v", counts, err)
			}

			if password != "" {
				live.PostgresPassword = "wrong-hunter2"
				_, err := start(t).Copy(t.Context(), []Container{live})
				if err == nil || strings.Contains(err.Error(), "hunter2") {
					t.Errorf("wrong password: %v", err)
				}
			}
		})
	}
}
