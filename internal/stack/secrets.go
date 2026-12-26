package stack

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Redactor blanks out the stack's secrets, as far as they can be recognised.
type Redactor struct{ all, long *strings.Replacer }

const (
	hidden = "[hidden]"

	// Blanking out anything shorter would leave a log unreadable.
	shortestSecret = 3
	// In a report, only values that can't be an ordinary word by accident.
	shortestInReport = 8
	largestSecret    = 1 << 20
)

// Log cleans text that an app wrote.
func (r *Redactor) Log(text string) string { return r.all.Replace(text) }

// Report cleans text that this program wrote. That never has secrets in it by
// design, so this is a safety net. It leaves short values alone, because a
// password such as "app" would otherwise blank out the names of services.
func (r *Redactor) Report(text string) string { return r.long.Replace(text) }

// Secrets collects the stack's secrets: settings whose name or value looks like
// one, passwords in addresses, and the contents of Compose secrets.
func Secrets(p *Project, cfg *Config) *Redactor {
	c := collector{}
	for _, l := range p.Containers {
		for _, kv := range l.env {
			name, value, _ := strings.Cut(kv, "=")
			c.setting(name, value)
		}
	}
	for _, svc := range cfg.Services {
		var env map[string]*string
		json.Unmarshal(svc["environment"], &env)
		for name, value := range env {
			if value != nil {
				c.setting(name, Unescape(*value))
			}
		}
		c.command(svc["command"])
		c.command(svc["entrypoint"])
		var health struct{ Test json.RawMessage }
		json.Unmarshal(svc["healthcheck"], &health)
		c.command(health.Test)
	}
	for _, text := range contents(cfg.Secrets) {
		c.whole(text)
	}
	for _, text := range contents(cfg.Configs) {
		c.text(text)
	}
	return c.redactor()
}

// contents reads what Compose secrets or configs hold.
func contents(section json.RawMessage) []string {
	var entries map[string]struct{ File, Content, Environment string }
	json.Unmarshal(section, &entries)
	var all []string
	for _, e := range entries {
		all = append(all, Unescape(e.Content))
		if e.Environment != "" {
			all = append(all, os.Getenv(e.Environment))
		}
		// Reading a pipe or a device could hang.
		if info, err := os.Stat(Unescape(e.File)); err == nil && info.Mode().IsRegular() && info.Size() <= largestSecret {
			if data, err := os.ReadFile(Unescape(e.File)); err == nil {
				all = append(all, string(data))
			}
		}
	}
	return all
}

type collector map[string]bool

var (
	// Parts of a name that give a secret away anywhere, and those that only do so
	// as a word of their own: "KEY" but not "KEYBOARD".
	secretPart = regexp.MustCompile(`(?i)pass|pwd|secret|token|credential|api_?key|private|dsn|webhook`)
	secretWord = regexp.MustCompile(`(?i)(^|[^a-z])(key|keys|auth|salt|pin|cred|creds|cookie|jwt|otp)([^a-z]|$)`)

	urlPassword = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s/@:]*:([^\s/@]+)@`)
	assignment  = regexp.MustCompile(`([A-Za-z0-9_.-]+)["']?\s*[=:]\s*(.+)`)
)

func isSecretName(name string) bool {
	upper := strings.ToUpper(name)
	return !strings.HasSuffix(upper, "_FILE") && !strings.HasSuffix(upper, "_PATH") &&
		(secretPart.MatchString(name) || secretWord.MatchString(name))
}

// looksRandom reports whether a value was probably generated, whatever its name.
func looksRandom(v string) bool {
	if len(v) < 16 {
		return false
	}
	letters, digits := false, false
	for _, r := range v {
		switch {
		case unicode.IsDigit(r):
			digits = true
		case unicode.IsLetter(r):
			letters = true
		case !strings.ContainsRune("+=_-", r):
			return false
		}
	}
	return letters && digits
}

func (c collector) add(v string) {
	v = strings.TrimSpace(v)
	if len(v) >= shortestSecret && !slices.Contains([]string{"true", "false", "yes", "none", "null"}, strings.ToLower(v)) {
		c[v] = true
	}
}

func (c collector) setting(name, value string) {
	if isSecretName(name) || looksRandom(value) {
		c.whole(value)
	}
	c.addresses(value)
}

func (c collector) addresses(text string) {
	for _, m := range urlPassword.FindAllStringSubmatch(text, -1) {
		c.add(m[1])
		if plain, err := url.PathUnescape(m[1]); err == nil {
			c.add(plain)
		}
	}
}

// whole adds a value that is all secret. Logs are cleaned in one go, but an app
// may print the lines of a key separately.
func (c collector) whole(value string) {
	c.add(value)
	for line := range strings.Lines(value) {
		if len(strings.TrimSpace(line)) >= shortestInReport {
			c.add(line)
		}
	}
}

// text looks for secrets among other things, such as in a configuration file.
func (c collector) text(text string) {
	c.addresses(text)
	for line := range strings.Lines(text) {
		if m := assignment.FindStringSubmatch(line); m != nil {
			c.setting(m[1], strings.Trim(strings.TrimSpace(m[2]), `"',;`))
		}
	}
}

// command looks through arguments such as "--password=x" and "--password x".
func (c collector) command(raw json.RawMessage) {
	var args []string
	json.Unmarshal(raw, &args)
	var words []string
	for _, a := range args {
		words = append(words, strings.Fields(Unescape(a))...)
	}
	for i, w := range words {
		c.addresses(w)
		name, value, ok := strings.Cut(w, "=")
		if ok {
			c.setting(name, strings.Trim(value, `"'`))
		} else if i+1 < len(words) && strings.HasPrefix(w, "-") && isSecretName(w) {
			c.add(strings.Trim(words[i+1], `"'`))
		}
	}
}

// redactor also looks for the ways an app might encode each secret.
func (c collector) redactor() *Redactor {
	forms := map[string]bool{}
	for v := range c {
		quoted, _ := json.Marshal(v)
		for _, f := range []string{
			v, url.QueryEscape(v), url.PathEscape(v), strings.Trim(string(quoted), `"`),
			base64.StdEncoding.EncodeToString([]byte(v)), base64.URLEncoding.EncodeToString([]byte(v)),
		} {
			forms[f] = true
		}
	}
	// The longest first, so that a secret that contains another is hidden whole.
	var ordered []string
	for f := range forms {
		ordered = append(ordered, f)
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	var all, long []string
	for _, f := range ordered {
		all = append(all, f, hidden)
		if len(f) >= shortestInReport {
			long = append(long, f, hidden)
		}
	}
	return &Redactor{strings.NewReplacer(all...), strings.NewReplacer(long...)}
}
