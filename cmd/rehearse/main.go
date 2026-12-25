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
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Exit codes. Callers such as updaters rely on these: only 0 means go ahead.
const (
	exitSafe     = 0
	exitCantTell = 2
)

const usage = `Usage: rehearse <stack>
       rehearse --cleanup

Try the update before it goes live.

<stack> is a name from "docker compose ls", or a path to the Compose file of a
running stack.

This early version finds the update, checks that the stack can be rehearsed, and
copies its data into an isolated place. It doesn't run the rehearsal yet, and it
never touches the live stack.

--cleanup removes anything left by a run that was interrupted.

Exit codes: 0 nothing to update (or cleaned up), 2 can't tell.
`

func main() {
	if code, handled := sandbox.Internal(os.Args[1:], os.Stdin, os.Stdout); handled {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code := run(ctx, docker.CLI{}, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, d docker.Runner, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rehearse", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	cleanup := flags.Bool("cleanup", false, "")
	if err := flags.Parse(args); err != nil {
		// Asking for help isn't a "safe" result, so even this doesn't exit 0.
		return exitCantTell
	}
	if *cleanup && flags.NArg() == 0 {
		return sweep(ctx, d, stdout)
	}
	if *cleanup || flags.NArg() != 1 {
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
	if code := report(out, project, cfg, changes); code == exitSafe {
		return code, nil
	}
	if !slices.ContainsFunc(changes, stack.Change.Changed) {
		return exitCantTell, nil
	}
	if err := prepare(ctx, d, project, cfg, out); err != nil {
		return 0, err
	}
	fmt.Fprintln(out, "\nCAN'T TELL: there is an update, but this version can't run the rehearsal yet.")
	fmt.Fprintln(out, "  Your live stack was not changed.")
	return exitCantTell, nil
}

// prepare builds the networks for a copy, proves nothing can get out of them,
// copies the stack's data, and removes it all again.
func prepare(ctx context.Context, d docker.Runner, p *stack.Project, cfg *stack.Config, out io.Writer) (err error) {
	if _, _, err := sandbox.Sweep(ctx, d); err != nil {
		return err
	}
	run, err := sandbox.Start(ctx, d)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := run.Close(ctx); closeErr != nil {
			err = errors.Join(err, closeErr)
		} else if err == nil {
			fmt.Fprintln(out, "  ✓ cleaned up")
		}
	}()
	if _, err := run.Networks(ctx, cfg.Networks); err != nil {
		return err
	}
	fmt.Fprintln(out, "  ✓ the copy is cut off from the network")

	started := time.Now()
	copies, err := run.Copy(ctx, live(p))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "  ✓ copied data (%s in %s)\n", sandbox.Size(copies.Bytes), time.Since(started).Round(time.Second))
	return nil
}

// live describes the stack's containers for copying. Their storage comes from the
// containers, not the Compose file, so it includes volumes that only the images
// ask for.
func live(p *stack.Project) []sandbox.Container {
	var all []sandbox.Container
	for _, c := range p.Containers {
		lc := sandbox.Container{
			ID:               c.ID,
			Image:            c.ImageID,
			Running:          c.Running,
			PostgresUser:     c.Getenv("POSTGRES_USER"),
			PostgresPassword: c.Getenv("POSTGRES_PASSWORD"),
		}
		for _, m := range c.Mounts {
			switch m.Type {
			case "volume":
				lc.Mounts = append(lc.Mounts, sandbox.Mount{Source: sandbox.Source{Volume: m.Name}, Destination: m.Destination})
			case "bind":
				lc.Mounts = append(lc.Mounts, sandbox.Mount{Source: sandbox.Source{Path: m.Source}, Destination: m.Destination})
			}
		}
		all = append(all, lc)
	}
	return all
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
		return exitCantTell // the caller goes on to rehearse it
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
