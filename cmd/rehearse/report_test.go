package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/rehearsal"
	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

func TestReport(t *testing.T) {
	at := time.Date(2026, 1, 2, 15, 4, 5, 0, time.Local)
	var progress bytes.Buffer
	r := newReport("shop", &progress)
	r.found([]stack.Change{
		{Service: "app", OldImage: "app:1", NewImage: "app:2", Old: "sha256:1", New: "sha256:2", ImageChanged: true},
		{Service: "cache", OldImage: "redis", NewImage: "redis"},
	}, &stack.Settings{StartEmpty: []string{"cache"}}, []string{"TZ"})
	r.step("the current version works on the copy", true)
	r.step("the update works on the copy", false)
	r.rehearsed(rehearsal.Outcome{
		Verdict: rehearsal.Failed, Reasons: []string{"app stopped with error code 1"}, NotTested: []string{"the data of cache"},
		Bytes: 4200, Copied: []sandbox.Taken{{Source: sandbox.Source{Volume: "db"}, Start: at, End: at.Add(time.Minute)}}, Logs: "/logs",
	})
	r.finish(nil)
	for _, want := range []string{"shop (2 services)", "app:1 -> app:2", "unchanged, starts empty (rehearse.yml)",
		"aren't set here: TZ", "✓ the current", "✗ the update"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("progress lacks %q:\n%s", want, &progress)
		}
	}
	var out bytes.Buffer
	r.writeResult(&out)
	const want = `
FAILED: this update would probably break shop.
  app stopped with error code 1
  Data copied: 4.2 KB, from 15:04:05 to 15:05:05
  Not tested:
    - the data of cache
  Logs from the copy: /logs
    Known secrets are hidden, but read them before you share them.
  Your live stack was not changed.
`
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", &out, want)
	}
	if r.ExitCode != exitFailed {
		t.Errorf("exit code %d", r.ExitCode)
	}
}

func TestJSONReport(t *testing.T) {
	r := newReport("shop", io.Discard)
	r.finish(nil)
	var out bytes.Buffer
	if err := r.writeJSON(&out); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// A report that nothing was filled in on must be the cautious one.
	if got["result"] != "cant_tell" || got["exit_code"] != 2.0 || got["version"] != 1.0 {
		t.Errorf("got %v", got)
	}
	for _, key := range []string{"reasons", "not_tested", "services", "notes", "copied"} {
		if _, ok := got[key].([]any); !ok {
			t.Errorf("%s is %v, not a list", key, got[key])
		}
	}
}

func TestFlagsInAnyOrder(t *testing.T) {
	if got := strings.Join(flagsFirst([]string{"shop", "--json"}), " "); got != "--json shop" {
		t.Errorf("got %q", got)
	}
}

func TestConfirm(t *testing.T) {
	r := newReport("shop", io.Discard)
	r.Services = []serviceReport{{Name: "app", ImageChanged: true}, {Name: "db"}}
	for _, tc := range []struct {
		answers string
		wanted  bool // --apply was given
		want    bool
	}{
		{"y\nshop\n", false, true},
		{" YES \n shop \n", false, true},
		{"y\n", false, false},
		{"y\ny\n", false, false},
		{"y\nShop\n", false, false},
		{"y\n\nshop\n", false, false},
		{"shop\n", false, false},
		{"\nshop\n", false, false},
		{"", false, false},
		{"shop\n", true, true},
		{"y\n", true, false},
		{"", true, false},
	} {
		var out bytes.Buffer
		if got := confirm(t.Context(), r, tc.wanted, strings.NewReader(tc.answers), &out); got != tc.want {
			t.Errorf("%q, --apply %v: got %v", tc.answers, tc.wanted, got)
		}
		if tc.want && !strings.Contains(out.String(), "not the copy: app.\n") {
			t.Errorf("didn't say what changes:\n%s", &out)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	never, _ := io.Pipe()
	if confirm(ctx, r, true, never, io.Discard) {
		t.Error("an interrupted question counted as a yes")
	}
}

func TestAppliedReport(t *testing.T) {
	for _, tc := range []struct {
		apply *rehearsal.Applied
		code  int
		want  string
	}{
		{nil, exitSafe, ""},
		{&rehearsal.Applied{Touched: true}, exitSafe, "APPLIED: shop"},
		{&rehearsal.Applied{Touched: true, Problems: []string{"x"}}, exitApplyFailed, "APPLIED, BUT shop"},
		{&rehearsal.Applied{Problems: []string{"x"}}, exitApplyFailed, "NOT APPLIED"},
	} {
		r := newReport("shop", io.Discard)
		// Once for the question, and again with the answer's outcome.
		r.rehearsed(rehearsal.Outcome{Verdict: rehearsal.Safe, NotTested: []string{"a"}})
		r.rehearsed(rehearsal.Outcome{Verdict: rehearsal.Safe, NotTested: []string{"a"}, Apply: tc.apply})
		r.finish(nil)
		var out bytes.Buffer
		r.writeApplied(&out)
		if r.ExitCode != tc.code || !strings.Contains(out.String(), tc.want) || len(r.NotTested) != 1 {
			t.Errorf("%+v: exit code %d, %q, %v", tc.apply, r.ExitCode, &out, r.NotTested)
		}
	}
}
