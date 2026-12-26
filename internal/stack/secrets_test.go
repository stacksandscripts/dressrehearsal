package stack

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecrets(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "key")
	if err := os.WriteFile(file, []byte("-----BEGIN KEY-----\nfirstkeyline\nsecondkeyline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &Project{Containers: []Container{{env: []string{"DB_PASSWORD=old-one", "PATH=/usr/bin"}}}}
	cfg := &Config{
		Services: map[string]map[string]json.RawMessage{"app": service(t, `{
			"environment": {"DB_PASS":"a$$b&c","APP_KEY":"k3y","LEVEL":"info","PORT":"8080","EMPTY":null,"API_TOKEN":"true",
				"URL":"postgres://shop:p%40ss@db/shop","SESSION":"0a1b2c3d4e5f6a7b8c9d","KEYBOARD":"qwerty","TLS_KEY_FILE":"/etc/tls"},
			"command": ["serve","--requirepass","fromflag","--admin-token=fromequals"],
			"healthcheck": {"test":["CMD-SHELL","curl http://u:fromcheck@localhost"]}
		}`)},
		Secrets: json.RawMessage(`{"k":{"file":"` + file + `"},"gone":{"file":"/nonexistent"}}`),
		Configs: json.RawMessage(`{"c":{"content":"name: visible\nadmin_password: \"fromconfig\"\n"}}`),
	}
	r := Secrets(p, cfg)
	for _, s := range []string{"old-one", "a$b&c", "a%24b%26c", `a$b\u0026c`, base64.StdEncoding.EncodeToString([]byte("a$b&c")), "k3y",
		"p%40ss", "p@ss", "0a1b2c3d4e5f6a7b8c9d", "fromflag", "fromequals", "fromcheck", "firstkeyline", "secondkeyline", "fromconfig"} {
		if got := r.Log("x " + s + " y"); got != "x [hidden] y" {
			t.Errorf("%s became %q", s, got)
		}
	}
	const harmless = "level info on port 8080 is true, qwerty /etc/tls /usr/bin visible serve postgres shop"
	if got := r.Log(harmless); got != harmless {
		t.Errorf("hid too much: %q", got)
	}
	if got := r.Report("k3y firstkeyline"); got != "k3y [hidden]" {
		t.Errorf("report: %q", got)
	}
}

func TestSecretInsideAnother(t *testing.T) {
	c := collector{}
	c.add("abc")
	c.add("abcdefgh")
	if got := c.redactor().Log("abcdefgh"); strings.Contains(got, "defgh") {
		t.Errorf("left part of the longer one: %q", got)
	}
}
