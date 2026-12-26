package rehearsal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

func TestNewMigration(t *testing.T) {
	const app = `{"image": "app:1", "container_name": "theapp", "scale": 3, "restart": "always",
		"networks": {"back": {"aliases": ["www"]}}, "depends_on": {"db": {"condition": "service_healthy"}},
		"volumes": [{"type": "volume", "source": "data", "target": "/data"}]}`
	db, base := build(t, "db", `{}`, &stack.Settings{}), build(t, "app", app, &stack.Settings{})
	in := Input{
		Config: &stack.Config{
			Services: map[string]map[string]json.RawMessage{"app": settings(t, app), "db": {}},
			Volumes:  map[string]string{"data": "proj_data"},
		},
		Settings: &stack.Settings{Migrate: &stack.Migration{Service: "app", Command: []string{"echo", "$HOME"}}},
	}
	r := &rehearsal{services: []*service{base, db}}
	m, err := r.newMigration(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if m.base != base || m.count != 1 || targets(m.after) != "/data=proj_data" || !m.change.Added {
		t.Errorf("got %+v", m)
	}
	// It must not answer in place of the app, or be started more than once.
	for _, key := range []string{"container_name", "scale", "restart"} {
		if _, ok := m.settings[key]; ok {
			t.Errorf("it kept %s", key)
		}
	}
	if s := string(m.settings["networks"]); s != `{"back":null}` {
		t.Errorf("networks: %s", s)
	}
	if s := string(m.settings["command"]); s != `["echo","$$HOME"]` {
		t.Errorf("command: %s", s)
	}
	if base.settings["container_name"] == nil {
		t.Error("the app's own settings were changed")
	}

	r.services = []*service{base}
	if _, err := r.newMigration(t.Context(), in); err == nil || !strings.Contains(err.Error(), "depends on db") {
		t.Errorf("a dependency that isn't running: got %v", err)
	}
}
