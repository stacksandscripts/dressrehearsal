package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/rehearsal"
	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Results as they appear in the JSON report.
const (
	resultSafe     = "safe"
	resultFailed   = "failed"
	resultCantTell = "cant_tell"
	resultNoUpdate = "nothing_to_update"
)

// report is the result of one run. Its JSON form is something other programs
// rely on, so only add to it; raise Version if that isn't possible.
type report struct {
	Version   int             `json:"version"`
	Stack     string          `json:"stack"`
	Result    string          `json:"result"`
	ExitCode  int             `json:"exit_code"`
	Reasons   []string        `json:"reasons"`
	NotTested []string        `json:"not_tested"`
	Services  []serviceReport `json:"services"`
	Migration string          `json:"migration,omitempty"` // the service whose migration command runs first
	Notes     []string        `json:"notes"`
	Copied    []copyReport    `json:"copied"`
	Bytes     int64           `json:"copied_bytes"`
	Logs      string          `json:"logs,omitempty"`
	Started   time.Time       `json:"started_at"`
	Finished  time.Time       `json:"finished_at"`

	Applied       bool     `json:"applied"` // the live stack was updated, even if something went wrong then
	ApplyProblems []string `json:"apply_problems"`

	tried    bool // to apply it
	shown    bool // the result has been printed
	progress io.Writer
	lastStep time.Time
}

type serviceReport struct {
	Name            string `json:"name"`
	OldImage        string `json:"old_image,omitempty"`
	NewImage        string `json:"new_image,omitempty"`
	OldVersion      string `json:"old_version,omitempty"`
	NewVersion      string `json:"new_version,omitempty"`
	ImageChanged    bool   `json:"image_changed"`
	SettingsChanged bool   `json:"settings_changed"`
	Added           bool   `json:"added"`
	BuiltLocally    bool   `json:"built_locally"`
}

type copyReport struct {
	Source   string    `json:"source"`
	Started  time.Time `json:"started_at"`
	Finished time.Time `json:"finished_at"`
}

func newReport(name string, progress io.Writer) *report {
	now := time.Now()
	return &report{
		Version: 1, Stack: name, Result: resultCantTell, Started: now, lastStep: now, progress: progress,
		// Empty lists rather than null are easier on whoever reads the JSON.
		Reasons: []string{}, NotTested: []string{}, Services: []serviceReport{}, Notes: []string{}, Copied: []copyReport{},
		ApplyProblems: []string{},
	}
}

// found records and shows what the update would change.
func (r *report) found(changes []stack.Change, s *stack.Settings, unset []string) {
	noun := "services"
	if len(changes) == 1 {
		noun = "service"
	}
	fmt.Fprintf(r.progress, "%s (%d %s)\n", r.Stack, len(changes), noun)
	w := tabwriter.NewWriter(r.progress, 0, 0, 3, ' ', 0)
	for _, c := range changes {
		what := describe(c)
		if slices.Contains(s.StartEmpty, c.Service) {
			what += ", starts empty (" + stack.SettingsFile + ")"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\n", c.Service, imageName(c), what)
		r.Services = append(r.Services, serviceReport{
			Name: c.Service, OldImage: c.OldImage, NewImage: c.NewImage, OldVersion: c.Old, NewVersion: c.New,
			ImageChanged: c.ImageChanged, SettingsChanged: c.SettingsChanged, Added: c.Added, BuiltLocally: c.BuiltLocally,
		})
	}
	w.Flush()
	if s.Migrate != nil {
		r.Migration = s.Migrate.Service
		fmt.Fprintf(r.progress, "\nBefore the updated app starts, the migration command of %s runs (%s).\n", r.Migration, stack.SettingsFile)
	}
	if len(unset) > 0 {
		note := "the Compose file uses variables that aren't set here: " + strings.Join(unset, ", ")
		r.Notes = append(r.Notes, note)
		fmt.Fprintf(r.progress, "\nNote: %s\n", note)
	}
	fmt.Fprintln(r.progress)
	r.lastStep = time.Now()
}

func (r *report) step(what string, ok bool) {
	mark := "✓"
	if !ok {
		mark = "✗"
	}
	took := ""
	if d := time.Since(r.lastStep).Round(time.Second); d > 0 {
		took = fmt.Sprintf(" (%v)", d)
	}
	r.lastStep = time.Now()
	fmt.Fprintf(r.progress, "  %s %s%s\n", mark, what, took)
}

// rehearsed records the outcome. It is called again once the update is applied.
func (r *report) rehearsed(o rehearsal.Outcome) {
	switch o.Verdict {
	case rehearsal.Safe:
		r.Result = resultSafe
	case rehearsal.Failed:
		r.Result = resultFailed
	}
	r.Reasons = append([]string{}, o.Reasons...)
	r.NotTested = append([]string{}, o.NotTested...)
	r.Copied = []copyReport{}
	if o.Apply != nil {
		r.tried, r.Applied = true, o.Apply.Touched
		r.ApplyProblems = append(r.ApplyProblems, o.Apply.Problems...)
	}
	r.Logs, r.Bytes = o.Logs, o.Bytes
	for _, c := range o.Copied {
		r.Copied = append(r.Copied, copyReport{c.Source.String(), c.Start.Round(time.Second), c.End.Round(time.Second)})
	}
	if o.LogsError != "" {
		r.Notes = append(r.Notes, "couldn't save the copy's logs: "+o.LogsError)
	}
}

// finish settles the exit code and makes sure that no secret slipped in.
func (r *report) finish(redactor *stack.Redactor) {
	r.Finished = time.Now().Round(time.Second)
	r.Started = r.Started.Round(time.Second)
	r.ExitCode = map[string]int{resultSafe: exitSafe, resultNoUpdate: exitSafe, resultFailed: exitFailed, resultCantTell: exitCantTell}[r.Result]
	if len(r.ApplyProblems) > 0 {
		r.ExitCode = exitApplyFailed
	}
	if redactor != nil {
		for _, list := range [][]string{r.ApplyProblems, r.Reasons, r.Notes, r.NotTested} {
			for i := range list {
				list[i] = redactor.Report(list[i])
			}
		}
	}
}

func (r *report) writeJSON(out io.Writer) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func (r *report) writeResult(out io.Writer) {
	r.shown = true
	reasons := r.Reasons
	switch r.Result {
	case resultNoUpdate:
		fmt.Fprintln(out, "Nothing to update.")
		return
	case resultSafe:
		fmt.Fprintf(out, "\nSAFE: the update to %s worked on a copy of your data.\n", r.Stack)
	case resultFailed:
		fmt.Fprintf(out, "\nFAILED: this update would probably break %s.\n", r.Stack)
	default:
		if len(r.Services) > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprint(out, "CAN'T TELL")
		if len(reasons) > 0 {
			fmt.Fprintf(out, ": %s", reasons[0])
			reasons = reasons[1:]
		}
		fmt.Fprintln(out)
	}
	for _, s := range reasons {
		fmt.Fprintf(out, "  %s\n", strings.TrimSpace(s))
	}
	if len(r.Copied) > 0 {
		const clock = "15:04:05"
		fmt.Fprintf(out, "  Data copied: %s, from %s to %s\n", sandbox.Size(r.Bytes),
			r.Copied[0].Started.Format(clock), r.Copied[len(r.Copied)-1].Finished.Format(clock))
	}
	if len(r.NotTested) > 0 {
		fmt.Fprintln(out, "  Not tested:")
		for _, n := range r.NotTested {
			fmt.Fprintf(out, "    - %s\n", n)
		}
	}
	for _, n := range r.Notes {
		if !strings.HasPrefix(n, "the Compose file") { // shown at the start
			fmt.Fprintf(out, "  Note: %s\n", n)
		}
	}
	if r.Logs != "" {
		fmt.Fprintf(out, "  Logs from the copy: %s\n", r.Logs)
		fmt.Fprintln(out, "    Known secrets are hidden, but read them before you share them.")
	}
	fmt.Fprintln(out, "  Your live stack was not changed.")
}

// writeApplied says how applying the update went, if that was tried.
func (r *report) writeApplied(out io.Writer) {
	if !r.tried {
		return
	}
	switch {
	case len(r.ApplyProblems) == 0:
		fmt.Fprintf(out, "\nAPPLIED: %s runs the update, and it works.\n", r.Stack)
		return
	case r.Applied:
		fmt.Fprintf(out, "\nAPPLIED, BUT %s HAS A PROBLEM:\n", r.Stack)
	default:
		fmt.Fprint(out, "\nNOT APPLIED:\n")
	}
	for _, p := range r.ApplyProblems {
		fmt.Fprintf(out, "  %s\n", p)
	}
	if r.Applied {
		fmt.Fprintf(out, "  To see why: docker compose -p %s logs\n", r.Stack)
		fmt.Fprintln(out, "  Going back to the old version may need your backup, if the update changed the data.")
	} else {
		fmt.Fprintln(out, "  Your live stack was not changed.")
	}
}
