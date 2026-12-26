// Command rehearse tries a Docker Compose update on a copy of the stack before
// the live one is touched.
package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
	"github.com/stacksandscripts/dressrehearsal/internal/rehearsal"
	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Exit codes. Callers such as updaters rely on these: only 0 means go ahead.
const (
	exitSafe        = 0
	exitFailed      = 1
	exitCantTell    = 2
	exitApplyFailed = 3
)

const usage = `Usage: rehearse <stack> [--apply] [--json]
       rehearse --cleanup

Try the update before it goes live.

<stack> is a name from "docker compose ls", or a path to the Compose file of a
running stack.

It copies the stack and its data into an isolated place, runs the current version
there, then the update, and says whether that worked. Exceptions and extra checks
go in rehearse.yml, beside the Compose file.

The live stack is only touched if you say so. In a terminal, a safe result offers
to apply the update, and you confirm by typing the stack's name.

--apply applies the update if the result is safe. In a terminal, you still type
the stack's name. In a script, or with --json, nothing is asked.
--json prints the result as JSON, and progress on standard error.
--cleanup removes anything left by a run that was interrupted.

Exit codes: 0 safe, nothing to update or cleaned up; 1 failed; 2 can't tell;
3 safe, but applying the update didn't work.
`

func main() {
	if code, handled := sandbox.Internal(os.Args[1:], os.Stdin, os.Stdout); handled {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	var answers io.Reader
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		answers = os.Stdin
	}
	code := run(ctx, docker.CLI{}, os.Args[1:], answers, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// run is the whole program. answers is where a person can answer questions, or
// nil if there is nobody to ask.
func run(ctx context.Context, d docker.Runner, args []string, answers io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rehearse", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	cleanup := flags.Bool("cleanup", false, "")
	asJSON := flags.Bool("json", false, "")
	apply := flags.Bool("apply", false, "")
	// Flags may also come after the name of the stack.
	if err := flags.Parse(flagsFirst(args)); err != nil {
		// Asking for help isn't a "safe" result, so even this doesn't exit 0.
		return exitCantTell
	}
	if *cleanup && !*asJSON && !*apply && flags.NArg() == 0 {
		return sweep(ctx, d, stdout)
	}
	if *cleanup || flags.NArg() != 1 {
		fmt.Fprint(stderr, usage)
		return exitCantTell
	}

	r := newReport(flags.Arg(0), stdout)
	if *asJSON {
		r.progress = stderr
	}
	var decide func() bool
	switch {
	case *asJSON || answers == nil:
		// Nobody can answer, so only --apply counts as a yes.
		if *apply {
			decide = func() bool {
				if !*asJSON {
					r.writeResult(stdout)
					fmt.Fprint(stdout, applying)
				}
				return true
			}
		}
	default:
		decide = func() bool {
			r.writeResult(stdout)
			return confirm(ctx, r, *apply, answers, stdout)
		}
	}
	redactor, err := check(ctx, d, flags.Arg(0), r, decide)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			err = errors.New("interrupted")
		}
		r.Result, r.shown = resultCantTell, false
		r.Reasons = append(r.Reasons, strings.Split(err.Error(), "\n")...)
	}
	r.finish(redactor)
	if *asJSON {
		if err := r.writeJSON(stdout); err != nil {
			fmt.Fprintf(stderr, "couldn't write the report: %v\n", err)
			return exitCantTell
		}
	} else {
		if !r.shown {
			r.writeResult(stdout)
		}
		r.writeApplied(stdout)
	}
	return r.ExitCode
}

const applying = "\nApplying it to the live stack. This can't be interrupted.\n"

// confirm asks twice whether to apply the update: a question, unless --apply
// already answered it, and then the stack's name, which nobody types by habit.
func confirm(ctx context.Context, r *report, wanted bool, answers io.Reader, out io.Writer) bool {
	lines := bufio.NewReader(answers)
	ask := func(question string) string {
		fmt.Fprint(out, question)
		line := make(chan string, 1)
		go func() {
			text, _ := lines.ReadString('\n')
			line <- strings.TrimSpace(text)
		}()
		select {
		case <-ctx.Done():
			fmt.Fprintln(out)
			return ""
		case text := <-line:
			return text
		}
	}

	if !wanted {
		if a := strings.ToLower(ask("\nApply this update to the live stack now? [y/N] ")); a != "y" && a != "yes" {
			return false
		}
	}
	var changing []string
	for _, s := range r.Services {
		if s.ImageChanged || s.SettingsChanged || s.Added {
			changing = append(changing, s.Name)
		}
	}
	migration := ""
	if r.Migration != "" {
		migration = fmt.Sprintf("It also runs the migration command of %s on the live data.\n", r.Migration)
	}
	name := ask(fmt.Sprintf("\nThis changes the live stack, not the copy: %s.\n%s"+
		"There is no automatic way back, so make sure you have a backup.\n"+
		"Type the stack's name (%s) to apply the update: ", strings.Join(changing, ", "), migration, r.Stack))
	if name != r.Stack {
		if ctx.Err() == nil {
			fmt.Fprintln(out, "That isn't the stack's name, so nothing was applied.")
		}
		return false
	}
	fmt.Fprint(out, applying)
	return true
}

// check fills in the report. An error means "can't tell". The redactor is nil if
// it failed before any secret was read. decide is asked whether to apply a safe
// update, and may be nil.
func check(ctx context.Context, d docker.Runner, name string, r *report, decide func() bool) (*stack.Redactor, error) {
	host, err := stack.ReadHost(ctx, d)
	if err != nil {
		return nil, err
	}
	project, err := stack.Find(ctx, d, name)
	if err != nil {
		return nil, err
	}
	r.Stack = project.Name
	cfg, err := stack.LoadConfig(ctx, d, project)
	if err != nil {
		return nil, err
	}
	redactor := stack.Secrets(project, cfg)
	settings, err := stack.LoadSettings(project, cfg)
	if err != nil {
		return redactor, err
	}
	if refusals := stack.Refusals(project, cfg, settings, host); len(refusals) > 0 {
		r.Reasons = append(r.Reasons, project.Name+" can't be rehearsed safely")
		for _, x := range refusals {
			if x.Service != "" {
				x.Reason = x.Service + ": " + x.Reason
			}
			r.Reasons = append(r.Reasons, x.Reason)
		}
		return redactor, nil
	}
	changes, err := stack.Changes(ctx, d, project, cfg)
	if err != nil {
		return redactor, err
	}
	r.found(changes, settings, cfg.UnsetVars)
	if !slices.ContainsFunc(changes, stack.Change.Changed) {
		if slices.ContainsFunc(changes, func(c stack.Change) bool { return c.BuiltLocally }) {
			r.Reasons = append(r.Reasons, "no other updates, but services built on this machine can't be checked for one")
		} else {
			r.Result = resultNoUpdate
		}
		return redactor, nil
	}
	in := rehearsal.Input{
		Project: project, Config: cfg, Settings: settings, Changes: changes, Redactor: redactor, Step: r.step,
	}
	if decide != nil {
		in.Apply = func(o rehearsal.Outcome) bool {
			r.rehearsed(o)
			r.finish(redactor)
			yes := decide()
			r.lastStep = time.Now()
			return yes
		}
	}
	outcome, err := rehearsal.Run(ctx, d, in)
	r.rehearsed(outcome)
	return redactor, err
}

// flagsFirst moves flags to the front, where the flag package looks for them.
// None of them takes a value.
func flagsFirst(args []string) []string {
	args = slices.Clone(args)
	slices.SortStableFunc(args, func(a, b string) int {
		return cmp.Compare(btoi(!strings.HasPrefix(a, "-")), btoi(!strings.HasPrefix(b, "-")))
	})
	return args
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func sweep(ctx context.Context, d docker.Runner, out io.Writer) int {
	cleaned, active, err := sandbox.Sweep(ctx, d)
	if len(cleaned) > 0 {
		fmt.Fprintf(out, "Removed what was left of %d interrupted run(s).\n", len(cleaned))
	} else if err == nil {
		fmt.Fprintln(out, "Nothing to clean up.")
	}
	if len(active) > 0 {
		fmt.Fprintf(out, "Left %d run(s) alone because they may still be going: %s\n", len(active), strings.Join(active, ", "))
	}
	if err != nil {
		fmt.Fprintf(out, "Clean-up failed: %v\n", err)
		return exitCantTell
	}
	return exitSafe
}

func imageName(c stack.Change) string {
	switch {
	case c.BuiltLocally:
		return "built on this machine"
	case c.OldImage != "" && c.OldImage != c.NewImage:
		return c.OldImage + " -> " + c.NewImage
	}
	return c.NewImage
}

func describe(c stack.Change) string {
	var parts []string
	switch {
	case c.Added:
		parts = append(parts, "new service")
	case c.ImageChanged:
		parts = append(parts, short(c.Old)+" -> "+short(c.New))
	case c.BuiltLocally:
		parts = append(parts, "rebuild not checked")
	}
	// A new image name also changes the settings fingerprint, so only mention
	// settings when they are the part that is known to differ.
	if c.SettingsChanged && (c.BuiltLocally || c.OldImage == c.NewImage) {
		parts = append(parts, "settings changed")
	} else if c.SettingsChanged && !c.ImageChanged {
		parts = append(parts, "same version, new name or settings")
	}
	if len(parts) == 0 {
		parts = append(parts, "unchanged")
	}
	if c.Stopped {
		parts = append(parts, "not running now")
	}
	return strings.Join(parts, ", ")
}

// short trims a fingerprint to a length people can compare by eye.
func short(digest string) string {
	const n = len("sha256:") + 12
	if len(digest) > n {
		return digest[:n]
	}
	return digest
}
