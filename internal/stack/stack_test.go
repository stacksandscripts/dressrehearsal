package stack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fake answers docker commands from a list of prefixes; the first match wins.
type fake []struct{ prefix, stdout, stderr string }

func (f fake) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	line := strings.Join(args, " ")
	for _, r := range f {
		if strings.HasPrefix(line, r.prefix) {
			if r.stdout == "" && r.stderr != "" {
				return nil, []byte(r.stderr), errors.New("exit status 1")
			}
			return []byte(r.stdout), []byte(r.stderr), nil
		}
	}
	return nil, nil, errors.New("unexpected command: " + line)
}

func (f fake) RunInput(ctx context.Context, _ io.Reader, args ...string) ([]byte, []byte, error) {
	return f.Run(ctx, args...)
}

func service(t *testing.T, settings string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(settings), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRefuseService(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "docker.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	host := &Host{Socket: sock, DataDir: "/var/lib/docker"}
	bind := func(src string) string {
		return `{"volumes":[{"type":"bind","source":"` + src + `","target":"/x","bind":{}}]}`
	}

	for name, tc := range map[string]struct{ settings, want string }{
		"ordinary": {`{"image":"a","command":null,"environment":{"A":"b"},"networks":{"default":null},
			"deploy":{"resources":{"limits":{"memory":"1"}},"placement":{}},"x-note":"hi","privileged":false}`, ""},
		"unused unknown setting":   {`{"some_new_thing":{}}`, ""},
		"unknown setting":          {`{"some_new_thing":{"a":0}}`, "some_new_thing"},
		"privileged":               {`{"privileged":true}`, "privileged"},
		"capabilities":             {`{"cap_add":["NET_ADMIN"]}`, "cap_add"},
		"docker api":               {`{"use_api_socket":true}`, "Docker itself"},
		"devices":                  {`{"devices":[{"source":"/dev/dri"}]}`, "hardware"},
		"gpus":                     {`{"gpus":[{"count":-1}]}`, "hardware"},
		"gpu reservation":          {`{"deploy":{"resources":{"reservations":{"devices":[{"count":1}]}}}}`, "hardware"},
		"host network":             {`{"network_mode":"host"}`, "its network"},
		"other container network":  {`{"network_mode":"container:abc"}`, "its network"},
		"sibling network":          {`{"network_mode":"service:vpn"}`, ""},
		"no network":               {`{"network_mode":"none"}`, ""},
		"host processes":           {`{"pid":"host"}`, "its processes"},
		"host memory":              {`{"ipc":"host"}`, "its memory"},
		"private memory":           {`{"ipc":"shareable"}`, ""},
		"host user namespace":      {`{"userns_mode":"host"}`, "userns_mode"},
		"weaker security":          {`{"security_opt":["no-new-privileges:true","seccomp=unconfined"]}`, "security_opt"},
		"stronger security":        {`{"security_opt":["no-new-privileges:true"]}`, ""},
		"volumes from":             {`{"volumes_from":["container:x"]}`, "volumes_from"},
		"swarm placement":          {`{"deploy":{"placement":{"constraints":["a"]}}}`, "deploy.placement"},
		"swarm global":             {`{"deploy":{"mode":"global"}}`, "deploy.mode"},
		"replicas":                 {`{"deploy":{"mode":"replicated","replicas":2}}`, ""},
		"plain folder":             {bind(dir + "/data"), ""},
		"socket":                   {bind(sock), "control over Docker"},
		"folder holding socket":    {bind(dir), "control over Docker"},
		"symlink to socket":        {bind(link), "control over Docker"},
		"standard socket":          {bind("/var/run/docker.sock"), "control over Docker"},
		"whole disk":               {bind("/"), "control over Docker"},
		"docker data":              {bind("/var/lib/docker/volumes/a"), "Docker's own data"},
		"parent of docker data":    {bind("/var/lib"), "Docker's own data"},
		"similar name":             {bind("/var/lib/docker-backups"), ""},
		"proc":                     {bind("/proc"), "live system"},
		"shared mounts":            {`{"volumes":[{"type":"bind","source":"/srv","bind":{"propagation":"rshared"}}]}`, "shares mounts"},
		"unknown mount":            {`{"volumes":[{"type":"npipe","target":"/x"}]}`, "npipe"},
		"hooks that run in a copy": {`{"post_start":[{"command":["x"],"privileged":true}]}`, "post_start"},
	} {
		t.Run(name, func(t *testing.T) {
			got := strings.Join(refuseService(service(t, tc.settings), host, false), "; ")
			if tc.want == "" && got != "" {
				t.Errorf("refused: %s", got)
			}
			if tc.want != "" && !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want something about %q", got, tc.want)
			}
		})
	}
}

func TestRefusalsAcrossTheStack(t *testing.T) {
	p := &Project{Containers: []Container{{Service: "app"}, {Service: "gone"}}}
	cfg := &Config{
		TopLevel: []string{"models", "services", "x-shared"},
		Services: map[string]map[string]json.RawMessage{
			"app":   service(t, `{"image":"a"}`),
			"debug": service(t, `{"image":"a","privileged":true,"profiles":["debug"]}`),
		},
	}
	got := Refusals(p, cfg, &Settings{}, &Host{Socket: "/run/docker.sock", DataDir: "/var/lib/docker"})
	if len(got) != 2 || !strings.Contains(got[0].Reason, "models") || got[1].Service != "gone" {
		t.Errorf("got %+v", got)
	}
}

func TestReadHostRefusesOtherMachines(t *testing.T) {
	const linux = `{"OSType":"linux","OperatingSystem":"Ubuntu","DockerRootDir":"/var/lib/docker"}`
	for name, tc := range map[string]struct{ info, endpoint, want string }{
		"local":     {linux, "unix:///run/docker.sock\n", ""},
		"ssh":       {linux, "ssh://me@box\n", "another machine"},
		"tcp":       {linux, "tcp://127.0.0.1:2375\n", "another machine"},
		"desktop":   {`{"OSType":"linux","OperatingSystem":"Docker Desktop"}`, "unix:///x\n", "Docker Desktop"},
		"no daemon": {`{"ServerErrors":["cannot connect"]}`, "", "cannot connect"},
	} {
		t.Run(name, func(t *testing.T) {
			host, err := ReadHost(t.Context(), fake{{"info", tc.info, ""}, {"context inspect", tc.endpoint, ""}})
			if tc.want == "" {
				if err != nil || host.Socket != "/run/docker.sock" {
					t.Errorf("got %+v, %v", host, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want something about %q", err, tc.want)
			}
		})
	}
}

func TestLoadConfigNeverQuotesCompose(t *testing.T) {
	p := &Project{Name: "app", Files: []string{"/srv/compose.yml"}, WorkingDir: "/srv"}
	for name, d := range map[string]fake{
		"compose fails": {{"compose", "", "invalid value hunter2"}},
		"bad output":    {{"compose", `{"services":"hunter2"}`, ""}},
	} {
		_, err := LoadConfig(t.Context(), d, p)
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestChanges(t *testing.T) {
	d := fake{
		{"buildx imagetools inspect app:1", "sha256:new\n", ""},
		{"buildx imagetools inspect db:1", "sha256:db\n", ""},
		{"buildx imagetools inspect gone:1", "", "ERROR: denied"},
		{"image inspect local:1", `[{"Id":"sha256:rebuilt"}]`, ""},
		// On classic image storage the ID differs from the registry's digest.
		{"image inspect sha256:app", `[{"Id":"sha256:app","RepoDigests":["app@sha256:old"]}]`, ""},
		{"image inspect sha256:db", `[{"Id":"sha256:dbid","RepoDigests":["db@sha256:db"]}]`, ""},
	}
	one := func(settings string, live ...Container) (Change, error) {
		cfg := &Config{
			Services: map[string]map[string]json.RawMessage{"s": service(t, settings)},
			Hashes:   map[string]string{"s": "h"},
		}
		got, err := Changes(t.Context(), d, &Project{Containers: live}, cfg)
		if len(got) == 0 {
			return Change{}, err
		}
		return got[0], err
	}
	app := Container{Service: "s", ImageID: "sha256:app", ImageRef: "app:1", ConfigHash: "h", Running: true}
	db := Container{Service: "s", ImageID: "sha256:db", ImageRef: "db:1", ConfigHash: "h", Running: true}

	c, err := one(`{"image":"app:1"}`, app)
	if err != nil || !c.ImageChanged || c.SettingsChanged || c.Old != "sha256:old" || c.New != "sha256:new" {
		t.Errorf("moved tag: %+v, %v", c, err)
	}
	c, err = one(`{"image":"db:1"}`, db)
	if err != nil || c.Changed() || c.Stopped {
		t.Errorf("unchanged: %+v, %v", c, err)
	}
	c, err = one(`{"image":"db:1"}`, db, app)
	if err != nil || !c.ImageChanged || c.Old != "sha256:old" {
		t.Errorf("one replica out of date: %+v, %v", c, err)
	}
	edited := db
	edited.ConfigHash, edited.Running = "other", false
	c, err = one(`{"image":"db:1"}`, edited)
	if err != nil || c.ImageChanged || !c.SettingsChanged || !c.Stopped {
		t.Errorf("edited settings: %+v, %v", c, err)
	}
	c, err = one(`{"image":"db:1@sha256:pin"}`, db)
	if err != nil || c.New != "sha256:pin" || !c.ImageChanged {
		t.Errorf("pinned: %+v, %v", c, err)
	}
	c, err = one(`{"image":"local:1","pull_policy":"never"}`, app)
	if err != nil || c.New != "sha256:rebuilt" || !c.ImageChanged {
		t.Errorf("local only: %+v, %v", c, err)
	}
	c, err = one(`{"image":"app:1"}`)
	if err != nil || !c.Added || c.Stopped {
		t.Errorf("new service: %+v, %v", c, err)
	}
	if _, err = one(`{"image":"gone:1"}`, app); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("registry failure must be an error, got %v", err)
	}
}

func TestWithoutDevices(t *testing.T) {
	svc := service(t, `{"devices":[{"source":"/dev/dri"}],"deploy":{"resources":{"reservations":{"devices":[{"count":1}]}}}}`)
	if got := refuseService(svc, &Host{}, true); len(got) != 0 {
		t.Errorf("refused: %v", got)
	}
}

func TestSettings(t *testing.T) {
	cfg := &Config{Services: map[string]map[string]json.RawMessage{"app": nil, "cache": nil}}
	load := func(text string) (*Settings, error) {
		dir := t.TempDir()
		if text != "" {
			if err := os.WriteFile(filepath.Join(dir, SettingsFile), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return LoadSettings(&Project{Files: []string{filepath.Join(dir, "compose.yml")}}, cfg)
	}
	s, err := load("")
	if err != nil || s.Timeout != defaultTimeout {
		t.Errorf("no file: %+v, %v", s, err)
	}
	s, err = load(`
start_empty: [cache]
read_only: [/srv/photos/]
ignore_changes: [app:/data/logs]
without_devices: [app]
checks: {app: {http: "http://app:8080/login", contains: "Sign in"}}
timeout: 90s
`)
	if err != nil || s.Timeout != 90*time.Second || s.ReadOnly[0] != "/srv/photos" || s.Checks["app"].Status != 200 {
		t.Errorf("full file: %+v, %v", s, err)
	}
	for text, want := range map[string]string{
		"start_emtpy: [cache]":              "start_emtpy",
		"start_empty: [redis]":              "redis",
		"without_devices: [redis]":          "redis",
		"read_only: [photos]":               "full path",
		"ignore_changes: [/logs]":           "service:/path",
		"checks: {app: {status: 200}}":      "http address",
		"checks: {web: {http: http://web}}": "web",
		"migrate: {service: redis}":         "redis",
		"migrate: {command: [x]}":           "migrate names",
		"timeout: -1s":                      "negative",
		"timeout: soon":                     "soon",
	} {
		if _, err := load(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want something about %q", text, err, want)
		}
	}
}

// The examples in the documentation have to work when somebody copies them.
func TestDocumentedSettings(t *testing.T) {
	var examples []string
	for _, path := range []string{"../../README.md", "../../docs/configuration.md"} {
		page, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		found := strings.Split(string(page), "```yaml\n")[1:]
		if len(found) == 0 {
			t.Errorf("found no examples in %s", path)
		}
		examples = append(examples, found...)
	}
	cfg := &Config{Services: map[string]map[string]json.RawMessage{"app": nil, "cache": nil, "transcoder": nil}}
	for _, e := range examples {
		e, _, _ = strings.Cut(e, "```")
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, SettingsFile), []byte(e), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSettings(&Project{Files: []string{filepath.Join(dir, "compose.yml")}}, cfg); err != nil {
			t.Errorf("%v in:\n%s", err, e)
		}
	}
}
