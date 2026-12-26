package rehearsal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

func settings(t *testing.T, text string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func build(t *testing.T, name, text string, s *stack.Settings, live ...stack.Container) *service {
	t.Helper()
	cfg := &stack.Config{
		Services: map[string]map[string]json.RawMessage{name: settings(t, text)},
		Volumes:  map[string]string{"data": "proj_data", "more": "proj_more"},
	}
	svc, err := newService(stack.Change{Service: name, Added: len(live) == 0}, live, cfg, s)
	if err != nil {
		t.Fatal(err)
	}
	svc.beforeImage, svc.afterImage = "old", "new"
	return svc
}

func targets(mounts []mount) string {
	var all []string
	for _, m := range mounts {
		all = append(all, m.target+"="+m.source.Volume+m.source.Path)
	}
	return strings.Join(all, " ")
}

func TestStorageBeforeAndAfter(t *testing.T) {
	anonymous := strings.Repeat("ab", 32)
	live := stack.Container{Mounts: []stack.Mount{
		{Type: "volume", Name: "proj_data", Destination: "/data", RW: true},
		{Type: "volume", Name: "proj_dropped", Destination: "/dropped", RW: true},
		{Type: "volume", Name: anonymous, Destination: "/cache", RW: true},
		{Type: "bind", Source: "/etc/key", Destination: "/run/secrets/key"},
	}}
	s := build(t, "app", `{
		"volumes": [
			{"type":"volume","source":"data","target":"/data","volume":{"subpath":"a"}},
			{"type":"bind","source":"/srv/$$x","target":"/new","bind":{}}
		],
		"secrets": [{"source":"key"}]
	}`, &stack.Settings{}, live)
	if got, want := targets(s.before), "/cache="+anonymous+" /data=proj_data /dropped=proj_dropped"; got != want {
		t.Errorf("before: %s\nwant    %s", got, want)
	}
	if got, want := targets(s.after), "/cache="+anonymous+" /data=proj_data /new=/srv/$x"; got != want {
		t.Errorf("after: %s\nwant   %s", got, want)
	}
	if s.before[1].subpath != "a" {
		t.Error("lost the subpath, which only the file knows")
	}
}

func TestPlanStorage(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "conf")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bind := func(path string) string { return `{"type":"bind","source":"` + path + `","target":"/b","bind":{}}` }
	data := `{"type":"volume","source":"data","target":"/data"}`
	more := `{"type":"volume","source":"more","target":"/more"}`
	exists := func(name string) bool { return name == "proj_data" }

	type list = []sandbox.Source
	volume, path := func(n string) sandbox.Source { return sandbox.Source{Volume: n} }, func(p string) sandbox.Source { return sandbox.Source{Path: p} }
	for name, tc := range map[string]struct {
		app, other          string
		settings            stack.Settings
		copy, empty, direct list
		wantErr             string
	}{
		"plain":           {app: data, copy: list{volume("proj_data")}},
		"new storage":     {app: more + "," + bind(dir+"/none"), empty: list{path(dir + "/none"), volume("proj_more")}},
		"declared empty":  {app: data + "," + bind(file), settings: stack.Settings{StartEmpty: []string{"app"}}, empty: list{volume("proj_data")}, copy: list{path(file)}},
		"shared empty":    {app: data, other: data, settings: stack.Settings{StartEmpty: []string{"app"}}, wantErr: "can't start empty"},
		"nested empty":    {app: bind(dir + "/sub"), other: bind(dir), settings: stack.Settings{StartEmpty: []string{"app"}}, wantErr: "overlaps"},
		"read directly":   {app: bind(dir), settings: stack.Settings{ReadOnly: []string{dir}}, direct: list{path(dir)}},
		"unused folder":   {app: data, settings: stack.Settings{ReadOnly: []string{"/srv/x"}}, wantErr: "no service mounts"},
		"ignored":         {app: data, settings: stack.Settings{IgnoreChanges: []string{"app:/data/logs"}}, copy: list{volume("proj_data")}},
		"ignored nowhere": {app: data, settings: stack.Settings{IgnoreChanges: []string{"app:/logs"}}, wantErr: "isn't in anything"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.MkdirAll(dir+"/sub", 0o700); err != nil {
				t.Fatal(err)
			}
			services := []*service{build(t, "app", `{"volumes":[`+tc.app+`]}`, &tc.settings), build(t, "other", `{"volumes":[`+tc.other+`]}`, &tc.settings)}
			st, err := planStorage(services, &tc.settings, exists)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want something about %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(st.copy, tc.copy) || !slices.Equal(st.empty, tc.empty) || !slices.Equal(st.direct, tc.direct) {
				t.Errorf("got %+v", st)
			}
			if name == "ignored" && !reflect.DeepEqual(st.ignore, map[sandbox.Source][]string{volume("proj_data"): {"logs"}}) {
				t.Errorf("ignores %v", st.ignore)
			}
		})
	}
}

func TestComposeFile(t *testing.T) {
	app := build(t, "app", `{
		"image": "app:1", "container_name": "theapp", "ports": [{"target":80}], "restart": "always",
		"labels": {"traefik.enable":"true","secret":"x"}, "logging": {"driver":"gelf"}, "dns": ["1.1.1.1"],
		"environment": {"A":"$$b"}, "networks": {"front": {"aliases":["web"],"ipv4_address":"10.0.0.2"}},
		"volumes": [{"type":"volume","source":"data","target":"/data"},{"type":"bind","source":"/run/x.sock","target":"/x"}],
		"depends_on": {"db":{"condition":"service_started"},"gone":{"condition":"service_started"}},
		"deploy": {"resources":{"limits":{"memory":"100"},"reservations":{"devices":[{"count":1}]}}},
		"mem_limit": "100", "x-note": 1
	}`, &stack.Settings{}, stack.Container{})
	app.before = app.after
	db := build(t, "db", `{"network_mode":"bridge"}`, &stack.Settings{})
	w := &world{
		project: "proj", labels: map[string]string{"run": "1"},
		networks: map[string]string{"front": "n0", "default": "n1"},
		places: map[sandbox.Source]place{
			{Volume: "proj_data"}: {volume: "copy", subpath: "s$"},
			{Path: "/run/x.sock"}: {skip: true},
		},
	}
	raw, err := w.compose([]*service{app, db}, true)
	if err != nil {
		t.Fatal(err)
	}
	var file struct{ Services map[string]map[string]any }
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	got := file.Services["app"]
	for key, want := range map[string]string{
		"image": `"new"`, "pull_policy": `"never"`, "restart": `"on-failure:10"`, "environment": `{"A":"$$b"}`, "mem_limit": `"100"`,
		"labels":     `{"com.centurylinklabs.watchtower.enable":"false","run":"1","traefik.enable":"false"}`,
		"networks":   `{"front":{"aliases":["web","theapp"]}}`,
		"depends_on": `{"db":{"condition":"service_started"}}`,
		"deploy":     `{"resources":{"limits":{"memory":"100"}}}`,
		"volumes":    `[{"read_only":false,"source":"copy","target":"/data","type":"volume","volume":{"nocopy":false,"subpath":"s$$"}}]`,
	} {
		if b, _ := json.Marshal(got[key]); string(b) != want {
			t.Errorf("%s: %s, want %s", key, b, want)
		}
	}
	for _, key := range []string{"ports", "container_name", "dns", "x-note"} {
		if _, ok := got[key]; ok {
			t.Errorf("kept %s", key)
		}
	}
	if b, _ := json.Marshal(file.Services["db"]["networks"]); string(b) != `{"default":{"aliases":["proj-db-1"]}}` {
		t.Errorf("the shared bridge became %s", b)
	}

	raw, err = w.compose([]*service{app, db}, false)
	if err != nil || strings.Contains(string(raw), `"db"`) {
		t.Errorf("a new service is in the copy of the current version: %v %s", err, raw)
	}
	app.settings["surprise"] = json.RawMessage("1")
	if _, err := w.compose([]*service{app, db}, true); err == nil {
		t.Error("an unknown setting was dropped without notice")
	}
	delete(app.settings, "surprise")
	w.secrets = json.RawMessage(`{"s":{"file":"/dev/null"}}`)
	if _, err := w.compose([]*service{app, db}, true); err == nil {
		t.Error("accepted a device as a secret")
	}
}

func TestAudit(t *testing.T) {
	r := &rehearsal{
		world:   &world{labels: map[string]string{"run": "1"}, networks: map[string]string{"default": "n0"}},
		volumes: map[string]bool{"v": true}, binds: map[string]bool{"/ro": true},
	}
	const good = `{"Config":{"Labels":{"run":"1"}},"HostConfig":{"NetworkMode":"n0","IpcMode":"private","LogConfig":{"Type":"json-file"}},"NetworkSettings":{"Networks":{"n0":null}},"Mounts":[{"Type":"volume","Name":"v","RW":true},{"Type":"bind","Source":"/ro"}]}`
	check := func(text string) string {
		var c container
		if err := json.Unmarshal([]byte(text), &c); err != nil {
			t.Fatal(err)
		}
		return r.audit(c, map[string]bool{"abc": true})
	}
	if got := check(good); got != "" {
		t.Errorf("a harmless container was refused: %s", got)
	}
	if got := check(strings.Replace(good, `"private"`, `"container:abc"`, 1)); got != "" {
		t.Errorf("sharing with the copy was refused: %s", got)
	}
	for name, edit := range map[string][2]string{
		"host network":   {`"NetworkMode":"n0"`, `"NetworkMode":"host"`},
		"live network":   {`{"n0":null}`, `{"n0":null,"proj_default":null}`},
		"live container": {`"private"`, `"container:live"`},
		"privileged":     {`"HostConfig":{`, `"HostConfig":{"Privileged":true,`},
		"capability":     {`"HostConfig":{`, `"HostConfig":{"CapAdd":["NET_ADMIN"],`},
		"unconfined":     {`"HostConfig":{`, `"HostConfig":{"SecurityOpt":["seccomp=unconfined"],`},
		"device":         {`"HostConfig":{`, `"HostConfig":{"Devices":[{}],`},
		"gpu":            {`"HostConfig":{`, `"HostConfig":{"DeviceRequests":[{}],`},
		"host processes": {`"HostConfig":{`, `"HostConfig":{"PidMode":"host",`},
		"port":           {`"HostConfig":{`, `"HostConfig":{"PortBindings":{"80/tcp":[{}]},`},
		"remote logs":    {`"json-file"`, `"syslog"`},
		"restarts":       {`"HostConfig":{`, `"HostConfig":{"RestartPolicy":{"Name":"always"},`},
		"no label":       {`"run":"1"`, `"run":"2"`},
		"live volume":    {`"Name":"v"`, `"Name":"proj_data"`},
		"live folder":    {`"/ro"`, `"/srv"`},
		"writable":       {`"/ro"`, `"/ro","RW":true`},
	} {
		if !strings.Contains(good, edit[0]) {
			t.Fatalf("%s: nothing to edit", name)
		}
		if got := check(strings.Replace(good, edit[0], edit[1], 1)); got == "" {
			t.Errorf("%s: not noticed", name)
		}
	}
}

func TestLook(t *testing.T) {
	job := build(t, "job", `{}`, &stack.Settings{}, stack.Container{})
	job.change.Stopped = true
	for name, tc := range map[string]struct {
		service, state string
		final, broken  bool
		want           string
	}{
		"running":      {"app", `{"Status":"running"}`, false, false, ""},
		"healthy":      {"app", `{"Status":"running","Health":{"Status":"healthy"}}`, false, false, ""},
		"starting":     {"app", `{"Status":"running","Health":{"Status":"starting"}}`, false, false, "still starting"},
		"unhealthy":    {"app", `{"Status":"running","Health":{"Status":"unhealthy"}}`, false, true, "health check"},
		"crashed":      {"app", `{"Status":"exited","ExitCode":3}`, true, true, "error code 3"},
		"crash loop":   {"app", `{"Status":"restarting","ExitCode":1}`, false, true, "keeps stopping"},
		"quit":         {"app", `{"Status":"exited"}`, true, false, "by itself"},
		"finished":     {"job", `{"Status":"exited"}`, false, false, ""},
		"job failed":   {"job", `{"Status":"exited","ExitCode":1}`, true, true, "error code 1"},
		"out of space": {"app", `{"Status":"exited","ExitCode":137,"OOMKilled":true}`, true, false, "memory"},
		"no program":   {"app", `{"Status":"created","ExitCode":127}`, true, true, "couldn't be started"},
	} {
		t.Run(name, func(t *testing.T) {
			app := build(t, "app", `{}`, &stack.Settings{}, stack.Container{})
			if tc.service == "job" {
				app = job
			}
			r := &rehearsal{services: []*service{app}}
			var c container
			if err := json.Unmarshal([]byte(tc.state), &c.State); err != nil {
				t.Fatal(err)
			}
			c.Config.Labels = map[string]string{labelService: tc.service}
			final, problems, _ := r.look([]container{c}, true, newWatch())
			if tc.want == "" {
				if final || len(problems) > 0 {
					t.Errorf("got %v", problems)
				}
				return
			}
			if len(problems) != 1 || final != tc.final || problems[0].broken != tc.broken || !strings.Contains(problems[0].text, tc.want) {
				t.Errorf("got %v, final %v", problems, final)
			}
		})
	}
	// Compose gave up, and a service that keeps crashing is just being started again.
	crashing := container{RestartCount: 3}
	crashing.Config.Labels = map[string]string{labelService: "app"}
	if err := json.Unmarshal([]byte(`{"Status": "running", "Health": {"Status": "starting"}}`), &crashing.State); err != nil {
		t.Fatal(err)
	}
	between := &rehearsal{services: []*service{build(t, "app", `{}`, &stack.Settings{}, stack.Container{})}}
	if _, problems, _ := between.look([]container{crashing}, true, nil); len(problems) != 1 || !problems[0].broken {
		t.Errorf("between two crashes: got %v", problems)
	}
	r := &rehearsal{services: []*service{job}}
	if _, problems, _ := r.look(nil, true, newWatch()); len(problems) != 1 {
		t.Errorf("a missing container wasn't noticed: %v", problems)
	}
}

func TestLost(t *testing.T) {
	had := map[string]bool{}
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		had[n] = true
	}
	got := lost(had, map[string]bool{"a": true, "new": true})
	if len(got) != 6 || !strings.HasSuffix(got[0], " b") || !strings.Contains(got[5], "2 more") {
		t.Errorf("got %q", got)
	}
	if got := lost(had, had); got != nil {
		t.Errorf("got %q", got)
	}
}

func TestExactImage(t *testing.T) {
	for name, want := range map[string]string{
		"nginx":                    "nginx@sha256:1",
		"nginx:1.2":                "nginx@sha256:1",
		"localhost:5000/a":         "localhost:5000/a@sha256:1",
		"localhost:5000/a:1@sha:2": "localhost:5000/a@sha256:1",
	} {
		if got := exactImage(name, "sha256:1"); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}
