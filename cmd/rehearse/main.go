// Command rehearse tries a Docker Compose update on a copy of the stack before
// the live one is touched.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Exit codes. Callers such as updaters rely on these: only 0 means go ahead.
const (
	exitSafe     = 0
	exitCantTell = 2
)

const usage = `Usage: rehearse <stack>

Try the update before it goes live.

<stack> is a name from "docker compose ls", or a path to the Compose file of a
running stack.

This early version only finds the update and checks that the stack can be
rehearsed. It doesn't run the rehearsal yet, and it changes nothing.

Exit codes: 0 nothing to update, 2 can't tell.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, docker.CLI{}, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, d docker.Runner, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rehearse", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	if err := flags.Parse(args); err != nil {
		// Asking for help isn't a "safe" result, so even this doesn't exit 0.
		return exitCantTell
	}
	if flags.NArg() != 1 {
		fmt.Fprint(stderr, usage)
		return exitCantTell
	}

	code, err := check(ctx, d, flags.Arg(0), stdout)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			err = errors.New("interrupted")
		}
		fmt.Fprintf(stdout, "CAN'T TELL: %v\n  Your live stack was not changed.\n", err)
		return exitCantTell
	}
	return code
}

func check(ctx context.Context, d docker.Runner, name string, out io.Writer) (int, error) {
	host, err := stack.ReadHost(ctx, d)
	if err != nil {
		return 0, err
	}
	project, err := stack.Find(ctx, d, name)
	if err != nil {
		return 0, err
	}
	cfg, err := stack.LoadConfig(ctx, d, project)
	if err != nil {
		return 0, err
	}
	refusals := stack.Refusals(project, cfg, host)
	if len(refusals) > 0 {
		fmt.Fprintf(out, "CAN'T TELL: %s can't be rehearsed safely.\n", project.Name)
		for _, r := range refusals {
			if r.Service != "" {
				fmt.Fprintf(out, "  %s: %s\n", r.Service, r.Reason)
			} else {
				fmt.Fprintf(out, "  %s\n", r.Reason)
			}
		}
		fmt.Fprintln(out, "  Your live stack was not changed.")
		return exitCantTell, nil
	}
	changes, err := stack.Changes(ctx, d, project, cfg)
	if err != nil {
		return 0, err
	}
	return report(out, project, cfg, changes), nil
}

func report(out io.Writer, p *stack.Project, cfg *stack.Config, changes []stack.Change) int {
	noun := "services"
	if len(changes) == 1 {
		noun = "service"
	}
	fmt.Fprintf(out, "%s (%d %s)\n", p.Name, len(changes), noun)

	updates, built := false, false
	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	for _, c := range changes {
		updates = updates || c.Changed()
		built = built || c.BuiltLocally
		fmt.Fprintf(w, "  %s\t%s\t%s\n", c.Service, imageName(c), describe(c))
	}
	w.Flush()

	if len(cfg.UnsetVars) > 0 {
		fmt.Fprintf(out, "\nNote: the Compose file uses variables that aren't set here: %s\n", strings.Join(cfg.UnsetVars, ", "))
	}
	fmt.Fprintln(out)

	switch {
	case updates:
		fmt.Fprintln(out, "CAN'T TELL: there is an update, but this version can't run the rehearsal yet.")
	case built:
		fmt.Fprintln(out, "CAN'T TELL: no other updates, but services built on this machine can't be checked for one.")
	default:
		fmt.Fprintln(out, "Nothing to update.")
		return exitSafe
	}
	fmt.Fprintln(out, "  Your live stack was not changed.")
	return exitCantTell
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
