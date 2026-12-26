//go:build integration

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
	"github.com/stacksandscripts/dressrehearsal/internal/rehearsal"
	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
)

// These tests use the real Docker on this machine and a throwaway registry, so
// that a new version can be published while a stack is running.

// The program copies and restarts itself, so the test binary has to be able to
// stand in for it.
func TestMain(m *testing.M) {
	if code, handled := sandbox.Internal(os.Args[1:], os.Stdin, os.Stdout); handled {
		os.Exit(code)
	}
	rehearsal.HoldFor = 3 * time.Second
	if os.Getenv("REHEARSE_TEST_MAIN") != "" {
		main()
	}
	os.Exit(testWithState(m))
}

// testWithState keeps the logs that the tests save out of the home folder.
func testWithState(m *testing.M) int {
	dir, err := os.MkdirTemp("", "rehearse-state")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	os.Setenv("XDG_STATE_HOME", dir)
	return m.Run()
}

// savedLogs returns the logs that an output points to.
func savedLogs(t *testing.T, out string) string {
	t.Helper()
	_, dir, ok := strings.Cut(out, "Logs from the copy: ")
	if !ok {
		return ""
	}
	dir, _, _ = strings.Cut(dir, "\n")
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no logs in %s (%v)", dir, err)
	}
	var all strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("others can read %s: %v", f, info.Mode())
		}
		all.Write(data)
	}
	return all.String()
}

const project = "dressrehearsal-test"

func dockerCmd(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("docker", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, &stderr)
	}
	return strings.TrimSpace(stdout.String())
}

// publish pushes a small image that runs script, then forgets the tag.
func publish(t *testing.T, ref, base, script string) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "app.sh"), script)
	write(t, filepath.Join(dir, "Dockerfile"), "FROM "+base+"\nCOPY app.sh /app.sh\nENTRYPOINT []\nCMD [\"sh\", \"/app.sh\"]\n")
	const tmp = "dressrehearsal-test-build"
	dockerCmd(t, "build", "--quiet", "--tag", tmp, dir)
	dockerCmd(t, "tag", tmp, ref+"-push")
	dockerCmd(t, "push", "--quiet", ref+"-push")
	dockerCmd(t, "buildx", "imagetools", "create", "--tag", ref, ref+"-push")
	dockerCmd(t, "rmi", tmp, ref+"-push")
}

// registry starts a throwaway registry and returns the name of an image in it.
func registry(t *testing.T) string {
	t.Helper()
	id := dockerCmd(t, "run", "--detach", "--rm", "--publish", "127.0.0.1::5000", "registry:2")
	t.Cleanup(func() { dockerCmd(t, "rm", "--force", "--volumes", id) })
	port := dockerCmd(t, "port", id, "5000/tcp")
	ref := "localhost" + port[strings.LastIndex(port, ":"):] + "/app"
	t.Cleanup(func() {
		if left := strings.Fields(dockerCmd(t, "images", "--quiet", ref)); len(left) > 0 {
			dockerCmd(t, append([]string{"rmi", "--force"}, left...)...)
		}
	})
	return ref
}

// up starts the live stack, and has it removed when the test ends.
func up(t *testing.T, file string) {
	t.Helper()
	t.Cleanup(func() {
		dockerCmd(t, "compose", "-p", project, "down", "--volumes", "--timeout", "0")
	})
	dockerCmd(t, "compose", "-p", project, "-f", file, "up", "--detach", "--quiet-pull", "--wait")
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fingerprint captures everything on the host that a check must not change.
func fingerprint(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, args := range [][]string{
		{"ps", "--all", "--no-trunc", "--format", "{{.ID}} {{.Image}} {{.State}}"},
		{"images", "--all", "--no-trunc", "--digests", "--format", "{{.Repository}}:{{.Tag}} {{.Digest}} {{.ID}}"},
		{"network", "ls", "--no-trunc", "--quiet"},
		{"volume", "ls", "--quiet"},
	} {
		// Docker doesn't list things in a fixed order.
		lines := strings.Split(dockerCmd(t, args...), "\n")
		slices.Sort(lines)
		fmt.Fprintln(&b, strings.Join(lines, "\n"))
	}
	return b.String()
}

func rehearse(t *testing.T, arg string) (int, string) {
	t.Helper()
	before := fingerprint(t)
	var out bytes.Buffer
	code := run(t.Context(), docker.CLI{}, []string{arg}, nil, &out, &out)
	if after := fingerprint(t); after != before {
		t.Errorf("rehearse %s changed the host\nbefore:\n%s\nafter:\n%s", arg, before, after)
	}
	if strings.Contains(out.String(), "hunter2") {
		t.Errorf("a secret was printed:\n%s", out.String())
	}
	if logs := savedLogs(t, out.String()); strings.Contains(logs, "hunter2") {
		t.Errorf("a secret was saved:\n%s", logs)
	}
	return code, out.String()
}

func expect(t *testing.T, arg string, wantCode int, want ...string) {
	t.Helper()
	code, out := rehearse(t, arg)
	if code != wantCode {
		t.Errorf("rehearse %s: exit code %d, want %d\n%s", arg, code, wantCode, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("rehearse %s: output lacks %q\n%s", arg, w, out)
		}
	}
}

const (
	// It is healthy while /tmp/ok exists.
	works  = "touch /tmp/ok; exec sleep 300\n"
	crash  = "exit 3\n"
	unwell = "echo password $PASSWORD; echo mistake >&2; exec sleep 300\n"

	health = `{test: ["CMD", "test", "-e", "/tmp/ok"], interval: 1s, retries: 2}`
)

func TestAgainstRealStack(t *testing.T) {
	ref := registry(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "compose.yml")
	compose := func(tag, extra string) {
		write(t, file, fmt.Sprintf(`
services:
  app:
    image: %s:%s
    init: true
    environment: {PASSWORD: "hunter2$$x"}
    volumes: ["data:/data"]
    healthcheck: %s
%s
volumes: {data: {}}
`, ref, tag, health, extra))
	}

	publish(t, ref+":1", "alpine:3", works)
	compose("1", "")
	up(t, file)

	expect(t, project, exitSafe, "unchanged", "Nothing to update")
	expect(t, file, exitSafe, "Nothing to update")
	expect(t, "no-such-stack", exitCantTell, "no running stack")

	publish(t, ref+":1", "alpine:3", "# two\n"+works)
	expect(t, project, exitSafe, "sha256:", " -> ", "cut off from the network", "copied data",
		"the current version works on the copy", "cleaned up", "SAFE")

	// Killed at many points, including while the copy is running.
	for _, delay := range []time.Duration{0, 200 * time.Millisecond, 500 * time.Millisecond, 900 * time.Millisecond,
		1800 * time.Millisecond, 4 * time.Second, 7 * time.Second, 12 * time.Second} {
		interrupt(t, syscall.SIGINT, delay)
		interrupt(t, syscall.SIGKILL, delay)
	}

	var jsonOut, progress bytes.Buffer
	code := run(t.Context(), docker.CLI{}, []string{project, "--json"}, nil, &jsonOut, &progress)
	var got report
	if err := json.Unmarshal(jsonOut.Bytes(), &got); err != nil {
		t.Fatalf("%v\n%s", err, &jsonOut)
	}
	if code != exitSafe || got.Result != resultSafe || got.Stack != project || len(got.Services) != 1 ||
		!got.Services[0].ImageChanged || len(got.Copied) != 1 || got.Logs != "" || strings.Contains(jsonOut.String(), "hunter2") {
		t.Errorf("exit code %d\n%s", code, &jsonOut)
	}
	if !strings.Contains(progress.String(), "✓ cleaned up") {
		t.Errorf("no progress: %s", &progress)
	}

	publish(t, ref+":2", "alpine:3", "# three\n"+works)
	compose("2", "")
	expect(t, project, exitSafe, ref+":1 -> "+ref+":2")

	compose("1", "    privileged: true\n")
	expect(t, project, exitCantTell, "can't be rehearsed safely", "app: runs as privileged")

	// Data that can't be copied yet stops the run, and still leaves nothing behind.
	dockerCmd(t, "compose", "-p", project, "exec", "app", "touch", "/data/dump.rdb")
	compose("2", "")
	expect(t, project, exitCantTell, "holds a Redis database")
	write(t, filepath.Join(dir, "rehearse.yml"), "start_empty: [app]\n")
	expect(t, project, exitSafe, "Not tested:", "the data of app, which started empty")
	write(t, filepath.Join(dir, "rehearse.yml"), "start_emtpy: [app]\n")
	expect(t, project, exitCantTell, "start_emtpy")

	if err := os.Remove(filepath.Join(dir, "rehearse.yml")); err != nil {
		t.Fatal(err)
	}
	compose("missing", "")
	expect(t, project, exitCantTell, "couldn't look up")

	write(t, file, "services: {app: {image: hunter2, nonsense: hunter2}}\n")
	expect(t, project, exitCantTell, "Compose can't read")
}

func TestBadUpdates(t *testing.T) {
	ref := registry(t)
	dir := t.TempDir()
	file, extra := filepath.Join(dir, "compose.yml"), filepath.Join(dir, "rehearse.yml")
	// Closing the connection before reading the whole request would reset it.
	const page = `cat > /answer <<'EOF'
while read -r line && [ "${#line}" -gt 1 ]; do :; done
printf "HTTP/1.0 $STATUS\r\n\r\nhunter2"
EOF
serve() { export STATUS="$1"; nc -lk -p 8080 -e sh /answer; }
`
	compose := func(tag, health string) {
		write(t, file, fmt.Sprintf(`
services:
  app:
    image: %s:%s
    init: true
    stop_grace_period: 1s
    restart: always
    environment: {PASSWORD: "hunter2$$x"}
    healthcheck: %s
`, ref, tag, health))
	}
	publish(t, ref+":1", "alpine:3", page+"touch /tmp/ok; serve '200 OK'\n")
	compose("1", health)
	up(t, file)
	write(t, extra, "timeout: 20s\n")

	publish(t, ref+":2", "alpine:3", unwell)
	compose("2", health)
	code, out := rehearse(t, project)
	logs := savedLogs(t, out)
	if code != exitFailed || !strings.Contains(out, "app fails its health check") {
		t.Errorf("exit code %d\n%s", code, out)
	}
	for _, want := range []string{"password [hidden]", "mistake", "Last health check: exit code 1"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the logs lack %q:\n%s", want, logs)
		}
	}

	publish(t, ref+":3", "alpine:3", crash)
	compose("3", health)
	expect(t, project, exitFailed, "error code 3")

	// The health check passes, but the page people open is broken.
	publish(t, ref+":7", "alpine:3", page+"touch /tmp/ok; serve '500 Oops'\n")
	compose("7", health+"\n    expose: [8080]")
	expect(t, project, exitFailed, "app's start page worked before the update, but gives a server error after it (status 500)")

	// Without a health check, starting proves nothing.
	publish(t, ref+":4", "alpine:3", page+"serve '500 Oops'\n")
	compose("4", "{disable: true}")
	expect(t, project, exitCantTell, "app started, but it has no health check")

	check := "timeout: 20s\nchecks: {app: {http: 'http://app:8080/', contains: '%s'}}\n"
	write(t, extra, fmt.Sprintf(check, "nt"))
	expect(t, project, exitFailed, "app fails its web check: answered with status 500, not 200")
	publish(t, ref+":5", "alpine:3", page+"echo new; serve '200 OK'\n")
	compose("5", "{disable: true}")
	expect(t, project, exitSafe, "SAFE")

	// It looks fine while it is still migrating. This one never finishes.
	publish(t, ref+":8", "alpine:3", page+"(while :; do :; done) & touch /tmp/ok; serve '200 OK'\n")
	compose("8", health)
	write(t, extra, "timeout: 20s\n")
	expect(t, project, exitCantTell, "app was still working hard when time ran out")
	// This one does.
	publish(t, ref+":9", "alpine:3", page+"timeout 12 sh -c 'while :; do :; done' & touch /tmp/ok; serve '200 OK'\n")
	compose("9", health)
	write(t, extra, "timeout: 60s\n")
	expect(t, project, exitSafe, "SAFE")

	// The current version needs a way out, which the copy doesn't have.
	write(t, extra, "timeout: 10s\n")
	publish(t, ref+":6", "alpine:3", "ip route | grep -q default && touch /tmp/ok; exec sleep 300\n")
	compose("6", health)
	dockerCmd(t, "compose", "-p", project, "-f", file, "up", "--detach", "--quiet-pull", "--wait")
	compose("5", health)
	expect(t, project, exitCantTell, "current version didn't work on the copy either", "app fails its health check")
}

// TestCopyIsHarmless gives a stack every kind of link to the outside that the
// copy has to lose, and an update that fails if it finds one.
func TestCopyIsHarmless(t *testing.T) {
	ref := registry(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "compose.yml")
	sock, err := net.Listen("unix", filepath.Join(dir, "live.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	for _, d := range []string{"files", "photos"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, d, "f"), "live")
	}
	write(t, filepath.Join(dir, "conf$x"), "conf")
	write(t, filepath.Join(dir, "key"), "hunter2")
	write(t, filepath.Join(dir, "rehearse.yml"), "timeout: 30s\nread_only: ["+dir+"/photos]\n")
	outside := project + "-outside"
	dockerCmd(t, "network", "create", outside)
	dockerCmd(t, "volume", "create", outside)
	t.Cleanup(func() {
		dockerCmd(t, "network", "rm", outside)
		dockerCmd(t, "volume", "rm", outside)
	})
	write(t, file, fmt.Sprintf(`
services:
  web:
    image: %s:web
    container_name: %s-web
    init: true
    ports: ["127.0.0.1::80"]
    labels: {traefik.enable: "true"}
    networks: [default, outside]
    environment: {DOLLAR: "a$$b"}
    secrets: [key]
    volumes:
      - ./files:/files
      - ./photos:/photos
      - ./conf$$x:/conf:ro
      - ./live.sock:/live.sock
      - external:/external
      - /anonymous
    healthcheck: %s
    depends_on: {job: {condition: service_completed_successfully}}
  job:
    image: alpine:3
    command: ["true"]
  side:
    image: alpine:3
    init: true
    command: ["sleep", "300"]
    network_mode: service:web
secrets: {key: {file: ./key}}
networks: {outside: {external: true, name: %[4]s}}
volumes: {external: {external: true, name: %[4]s}}
`, ref, project, health, outside))
	publish(t, ref+":web", "alpine:3", "echo live > /anonymous/f; echo live > /external/f\n"+works)
	up(t, file)
	publish(t, ref+":web", "alpine:3", `# Each check has its own error code, so that a failure says which one it was.
[ ! -e /live.sock ] || exit 10
[ "$(cat /conf)" = conf ] || exit 11
[ "$(cat /anonymous/f)" = live ] || exit 12
[ "$(cat /external/f)" = live ] || exit 13
[ "$(cat /files/f)" = live ] || exit 14
[ "$(cat /photos/f)" = live ] || exit 15
[ "$DOLLAR" = 'a$b' ] || exit 16
[ "$(cat /run/secrets/key)" = hunter2 ] || exit 17
# Not nslookup, which fails if the machine has a search domain.
getent hosts `+project+`-web || exit 18
nc -w 2 -z 1.1.1.1 443 && exit 19
touch /photos/f && exit 20
echo changed | tee /files/f /anonymous/f /external/f || exit 21
`+works)
	expect(t, project, exitSafe, "side   alpine:3                  unchanged", "SAFE", "writing to "+dir+"/photos")
	for name, got := range map[string]string{
		"folder":    dockerCmd(t, "exec", project+"-web", "cat", "/files/f"),
		"external":  dockerCmd(t, "exec", project+"-web", "cat", "/external/f"),
		"anonymous": dockerCmd(t, "exec", project+"-web", "cat", "/anonymous/f"),
	} {
		if got != "live" {
			t.Errorf("the live %s now says %q", name, got)
		}
	}
}

func TestApply(t *testing.T) {
	ref := registry(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "compose.yml")
	compose := func(tag, optional string) {
		write(t, file, fmt.Sprintf(`
services:
  app:
    image: %s:%s
    init: true
    environment: {PASSWORD: "hunter2$$x"}
    volumes: ["data:/data"]
    healthcheck: %s
  optional:
    image: %[1]s:%[2]s
    profiles: [extra]
    labels: {a: "%[4]s"}
volumes: {data: {}}
`, ref, tag, health, optional))
	}
	try := func(answer string, args ...string) (int, string) {
		t.Helper()
		var out bytes.Buffer
		var answers io.Reader
		if answer != "" {
			answers = strings.NewReader(answer)
		}
		code := run(t.Context(), docker.CLI{}, append([]string{project}, args...), answers, &out, &out)
		if left := dockerCmd(t, "ps", "-aq", "--filter", "label=dressrehearsal.run") + dockerCmd(t, "volume", "ls", "-q", "--filter", "label=dressrehearsal.run"); left != "" {
			t.Errorf("left %s behind", left)
		}
		if strings.Contains(out.String(), "hunter2") {
			t.Errorf("a secret was printed:\n%s", &out)
		}
		return code, out.String()
	}
	check := func(code, wantCode int, out string, want ...string) {
		t.Helper()
		if code != wantCode {
			t.Errorf("exit code %d, want %d\n%s", code, wantCode, out)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("output lacks %q\n%s", w, out)
			}
		}
	}
	live := func(command string) string {
		t.Helper()
		return dockerCmd(t, "compose", "-p", project, "exec", "-T", "app", "sh", "-c", command)
	}

	publish(t, ref+":1", "alpine:3", "echo one >> /data/log\n"+works)
	compose("1", "x")
	up(t, file)

	// A newer version comes out while the person decides. They get the one that
	// was rehearsed.
	publish(t, ref+":1", "alpine:3", "echo two >> /data/log\n"+works)
	before := fingerprint(t)
	code, out := try("\n")
	check(code, exitSafe, out, "SAFE", "[y/N]", "Your live stack was not changed")
	if after := fingerprint(t); after != before {
		t.Errorf("saying no changed the host\nbefore:\n%s\nafter:\n%s", before, after)
	}
	code, out = try("y\ny\n")
	check(code, exitSafe, out, "Type the stack's name ("+project+")", "nothing was applied")
	if after := fingerprint(t); after != before {
		t.Errorf("a wrong name changed the host\nbefore:\n%s\nafter:\n%s", before, after)
	}
	var out2 bytes.Buffer
	code = run(t.Context(), docker.CLI{}, []string{project}, readerFunc(func(p []byte) (int, error) {
		publish(t, ref+":1", "alpine:3", "echo three >> /data/log\n"+works)
		return copy(p, "yes\n"+project+"\n"), nil
	}), &out2, &out2)
	check(code, exitSafe, out2.String(), "SAFE", "✓ the live stack works", "APPLIED: "+project+" runs the update")
	if got := live("cat /data/log"); got != "one\ntwo" {
		t.Errorf("the live data is %q", got)
	}
	if got := dockerCmd(t, "compose", "-p", project, "ps", "--all", "--services"); got != "app" {
		t.Errorf("the stack now has %q", got)
	}

	// The third version is an update again, and Compose agrees that the second
	// was fully applied.
	code, out = try("", "--apply", "--json")
	var got report
	if err := json.Unmarshal([]byte(out[strings.Index(out, "\n{")+1:]), &got); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if code != exitSafe || !got.Applied || got.Result != resultSafe || len(got.ApplyProblems) != 0 || !got.Services[0].ImageChanged || got.Services[0].SettingsChanged {
		t.Errorf("exit code %d\n%s", code, out)
	}
	expect(t, project, exitSafe, "Nothing to update")

	// If the file changes meanwhile, the rehearsal says nothing about it.
	publish(t, ref+":4", "alpine:3", "echo four >> /data/log\n"+works)
	compose("4", "x")
	out2.Reset()
	before = fingerprint(t)
	code = run(t.Context(), docker.CLI{}, []string{project}, readerFunc(func(p []byte) (int, error) {
		compose("4", "y")
		return copy(p, "y\n"+project+"\n"), nil
	}), &out2, &out2)
	check(code, exitApplyFailed, out2.String(), "NOT APPLIED", "Compose configuration changed", "Your live stack was not changed")
	if after := fingerprint(t); after != before {
		t.Errorf("a refused update changed the host\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// This one works on the copy, and breaks where there is a way out.
	write(t, filepath.Join(dir, "rehearse.yml"), "timeout: 15s\n")
	publish(t, ref+":5", "alpine:3", "ip route | grep -q default || touch /tmp/ok\nexec sleep 300\n")
	compose("5", "x")
	code, out = try("", "--apply")
	check(code, exitApplyFailed, out, "SAFE", "APPLIED, BUT "+project+" HAS A PROBLEM", "app fails its health check", "docker compose -p "+project+" logs")

	// An unsafe update is never applied.
	publish(t, ref+":6", "alpine:3", crash)
	compose("6", "x")
	dockerCmd(t, "compose", "-p", project, "exec", "app", "touch", "/tmp/ok")
	code, out = try(project+"\n", "--apply")
	if code == exitSafe || strings.Contains(out, "APPLIED") || strings.Contains(out, "Applying") {
		t.Errorf("exit code %d\n%s", code, out)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestLostData(t *testing.T) {
	ref := registry(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "compose.yml")
	if err := os.Mkdir(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "files", "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE notes (x); INSERT INTO notes VALUES (1); CREATE TABLE unused (x)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	compose := func(tag, postgres string) {
		write(t, file, fmt.Sprintf(`
services:
  app:
    image: %s:%s
    init: true
    environment: {PGHOST: db, PGUSER: shop, PGPASSWORD: hunter2, PGDATABASE: shop}
    volumes: ["./files:/files"]
    healthcheck: %s
    depends_on: {db: {condition: service_healthy}}
  db:
    image: postgres:%s-alpine
    environment: {POSTGRES_USER: shop, POSTGRES_PASSWORD: hunter2}
    volumes: ["db:/var/lib/postgresql/data"]
    healthcheck: {test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "shop"], interval: 1s, retries: 30}
volumes: {db: {}}
`, ref, tag, health, postgres))
	}
	publish(t, ref+":1", "postgres:16-alpine", works)
	compose("1", "16")
	up(t, file)
	query := func(q string) string {
		return dockerCmd(t, "compose", "-p", project, "exec", "-T", "db", "psql", "-U", "shop", "-Atc", q)
	}
	query(`CREATE TABLE "Or'ders" (x int); INSERT INTO "Or'ders" VALUES (1); CREATE TABLE unused (x int)`)

	publish(t, ref+":2", "postgres:16-alpine", "set -e; psql -c 'ALTER TABLE \"Or'\"'\"'ders\" ADD y int'; "+works)
	compose("2", "16")
	expect(t, project, exitSafe, "SAFE")

	publish(t, ref+":3", "postgres:16-alpine", "set -e; psql -c 'DELETE FROM \"Or'\"'\"'ders\"'; rm /files/app.db; "+works)
	compose("3", "16")
	expect(t, project, exitCantTell, "table public.Or'ders in database shop (db)", "table notes in app.db")

	compose("1", "17")
	expect(t, project, exitFailed, "db stopped with error code 1")

	if got := query(`SELECT count(*) FROM "Or'ders"`); got != "1" {
		t.Errorf("the live table has %s rows", got)
	}
}

// interrupt runs rehearse as a separate process, sends it a signal once it has
// started creating things, and waits until everything it made is gone.
func interrupt(t *testing.T, sig syscall.Signal, delay time.Duration) {
	t.Helper()
	before := fingerprint(t)
	var out bytes.Buffer
	cmd := exec.Command("/proc/self/exe", project)
	cmd.Env = append(os.Environ(), "REHEARSE_TEST_MAIN=1")
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ours := func() string {
		return dockerCmd(t, "images", "--quiet", "--filter", "label=dressrehearsal.run") +
			dockerCmd(t, "network", "ls", "--quiet", "--filter", "label=dressrehearsal.run") +
			dockerCmd(t, "ps", "--all", "--quiet", "--filter", "label=dressrehearsal.run")
	}
	deadline := time.Now().Add(30 * time.Second)
	for ours() == "" {
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatalf("it never created anything:\n%s", &out)
		}
	}
	time.Sleep(delay)
	cmd.Process.Signal(sig)
	cmd.Wait()
	if sig != syscall.SIGKILL {
		// Later signals can arrive once it is already tidying up, which is fine.
		interrupted := delay > 0 || strings.Contains(out.String(), "interrupted")
		if cmd.ProcessState.ExitCode() != exitCantTell || !interrupted {
			t.Errorf("%v after %v: %v\n%s", sig, delay, cmd.ProcessState, &out)
		}
		if left := ours(); left != "" {
			t.Errorf("%v after %v: left %s", sig, delay, left)
		}
	}
	for ours() != "" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if after := fingerprint(t); after != before {
		t.Errorf("%v after %v left something behind\nbefore:\n%s\nafter:\n%s", sig, delay, before, after)
	}
}

// TestMigration updates an app whose data is migrated by a separate command.
func TestMigration(t *testing.T) {
	ref := registry(t)
	dir := t.TempDir()
	file, extra := filepath.Join(dir, "compose.yml"), filepath.Join(dir, "rehearse.yml")
	// It is always healthy, but its page only works with the right data.
	app := func(version string) string {
		return `[ -e /data/version ] || echo 1 >/data/version
cat > /answer <<'EOF'
while read -r line && [ "${#line}" -gt 1 ]; do :; done
status="500 Oops"; [ "$(cat /data/version)" = ` + version + ` ] && status="200 OK"
printf "HTTP/1.0 $status\r\n\r\n"
EOF
touch /tmp/ok; exec nc -lk -p 8080 -e sh /answer
`
	}
	compose := func(tag string) {
		write(t, file, fmt.Sprintf(`
services:
  app:
    image: %[1]s:%[2]s
    init: true
    container_name: %[4]s-named
    expose: [8080]
    healthcheck: %[3]s
    volumes: ["data:/data"]
    depends_on: {db: {condition: service_healthy}}
  db:
    image: %[1]s:db%[2]s
    init: true
    healthcheck: %[3]s
  tool:
    image: %[1]s:tool
    profiles: [tools]
    volumes: ["data:/data"]
    depends_on: {db: {condition: service_healthy}}
volumes: {data: {}}
`, ref, tag, health, project))
	}
	version := func() string { return dockerCmd(t, "exec", project+"-named", "cat", "/data/version") }
	publish(t, ref+":1", "alpine:3", app("1"))
	publish(t, ref+":2", "alpine:3", app("2"))
	publish(t, ref+":db1", "alpine:3", works)
	publish(t, ref+":db2", "alpine:3", "echo 2; "+works)
	publish(t, ref+":tool", "alpine:3", "echo 2 >/data/version\n")
	compose("1")
	up(t, file)
	compose("2")

	write(t, extra, "timeout: 15s\n")
	expect(t, project, exitFailed, "(status 500); if a separate command migrates its data, name that under migrate in rehearse.yml")

	write(t, extra, "timeout: 15s\nmigrate: {service: tool}\n")
	expect(t, project, exitSafe, "the migration command of tool runs", "✓ the migration ran on the copy", "SAFE")
	write(t, extra, "timeout: 15s\nmigrate: {service: tool, command: [sh, -c, 'a=4; exit $a']}\n")
	expect(t, project, exitFailed, "✗ the migration ran on the copy", "the migration command stopped with error code 4")
	if v := version(); v != "1" {
		t.Fatalf("a rehearsal changed the live data to version %q", v)
	}

	apply := func(command string, wantCode int, want ...string) {
		t.Helper()
		write(t, extra, "timeout: 15s\nmigrate: {service: app, command: [sh, -c, '"+command+"']}\n")
		var out bytes.Buffer
		if code := run(t.Context(), docker.CLI{}, []string{project, "--apply"}, nil, &out, &out); code != wantCode {
			t.Errorf("exit code %d, want %d\n%s", code, wantCode, &out)
		}
		for _, w := range want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("output lacks %q\n%s", w, &out)
			}
		}
	}
	migrations := func() []string {
		return strings.Fields(dockerCmd(t, "ps", "--all", "--quiet", "--filter", "name="+project+"-migration-"))
	}
	// Only the live stack has a way out, so this breaks there and not on the copy.
	apply("ip route | grep -q default && exit 5; echo 2 >/data/version", exitApplyFailed,
		"SAFE", "✗ the migration ran on the live stack", "docker logs "+project+"-migration-")
	if v, image := version(), dockerCmd(t, "inspect", "--format", "{{.Config.Image}}", project+"-named"); v != "1" || image != ref+":1" {
		t.Errorf("the app was updated after a failed migration: data %q, image %s", v, image)
	}
	kept := migrations()
	if len(kept) != 1 {
		t.Fatalf("got %d containers with the logs of the failed migration, want 1", len(kept))
	}
	dockerCmd(t, "rm", kept[0])

	// The database has to be updated before the migration runs.
	apply("echo 2 >/data/version", exitSafe, "✓ the migration ran on the live stack", "APPLIED")
	if v := version(); v != "2" {
		t.Errorf("the live data has version %q", v)
	}
	if image := dockerCmd(t, "inspect", "--format", "{{.Config.Image}}", project+"-db-1"); image != ref+":db2" {
		t.Errorf("the database runs %s", image)
	}
	if left := migrations(); len(left) > 0 {
		t.Errorf("containers were left behind: %v", left)
	}
}
