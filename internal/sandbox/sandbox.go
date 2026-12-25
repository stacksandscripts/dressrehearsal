// Package sandbox creates everything a rehearsal needs on the Docker host,
// proves that it is cut off from the outside, and removes it again.
package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

const (
	labelRun   = "dressrehearsal.run"
	labelOwner = "dressrehearsal.owner"
	labelImage = "dressrehearsal.image" // on a volume that notes a downloaded image

	cleanupTimeout = 2 * time.Minute
)

// Run is one rehearsal's set of temporary Docker resources.
type Run struct {
	ID string

	d      docker.Runner
	owner  string
	labels []string // arguments that label whatever a command creates
	count  int      // of volumes, to name them
	helper string   // image that contains this program and nothing else
	reaper *reaper
}

// Start prepares a run. The caller must call Close, whatever happens next.
func Start(ctx context.Context, d docker.Runner) (*Run, error) {
	me, err := self()
	if err != nil {
		return nil, fmt.Errorf("couldn't identify this process: %w", err)
	}
	program, err := staticProgram()
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 6)
	rand.Read(raw)
	id := hex.EncodeToString(raw)

	r := &Run{
		ID:     id,
		d:      d,
		owner:  me.String(),
		labels: []string{"--label", labelRun + "=" + id, "--label", labelOwner + "=" + me.String()},
		helper: "dressrehearsal-helper:" + id,
	}
	// The reaper has to be watching before there is anything to clean up.
	if r.reaper, err = startReaper(id); err != nil {
		return nil, fmt.Errorf("couldn't start the clean-up process: %w", err)
	}
	_, stderr, err := d.RunInput(ctx, program, "import",
		"--change", "LABEL "+labelRun+"="+id+" "+labelOwner+"="+me.String(),
		"--change", `ENTRYPOINT ["/rehearse"]`,
		"-", r.helper)
	if err != nil {
		return nil, errors.Join(docker.Error("couldn't create the helper image", err, stderr), r.Close(ctx))
	}
	return r, nil
}

// Project is the Compose project name for the copy.
func (r *Run) Project() string { return "dressrehearsal-" + r.ID }

// Labels must be on every container of the copy, or clean-up won't find it.
func (r *Run) Labels() map[string]string {
	return map[string]string{labelRun: r.ID, labelOwner: r.owner}
}

// Volume creates an empty volume.
func (r *Run) Volume(ctx context.Context, extraLabels ...string) (string, error) {
	name := fmt.Sprintf("dressrehearsal-%s-%d", r.ID, r.count)
	r.count++
	args := slices.Concat([]string{"volume", "create"}, r.labels)
	for _, l := range extraLabels {
		args = append(args, "--label", l)
	}
	if _, stderr, err := r.d.Run(ctx, append(args, name)...); err != nil {
		return "", docker.Error("couldn't create a volume", err, stderr)
	}
	return name, nil
}

// Pull downloads an image by its digest, which leaves local tags alone. The
// image is removed with the rest of the run, unless it was already here.
func (r *Run) Pull(ctx context.Context, ref, platform string) error {
	if _, _, err := r.d.Run(ctx, "image", "inspect", ref); err == nil {
		return nil
	}
	// A downloaded image can't be labelled, so leave a note first. That way it
	// is cleaned up even if this program is killed during the download.
	if _, err := r.Volume(ctx, labelImage+"="+ref); err != nil {
		return err
	}
	args := []string{"pull", "--quiet"}
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	if _, stderr, err := r.d.Run(ctx, append(args, ref)...); err != nil {
		return docker.Error("couldn't download "+ref, err, stderr)
	}
	return nil
}

// CheckRoom fails if the disk is already too full to download anything.
func (r *Run) CheckRoom(ctx context.Context) error {
	volume, err := r.Volume(ctx)
	if err != nil {
		return err
	}
	res, err := r.onVolume(ctx, Source{Volume: volume}, volume, nil, cmdRoom, nil)
	if err != nil {
		return err
	}
	return enoughRoom(0, res.Report.DiskFree, res.Report.DiskTotal)
}

// CloseCopy removes the copy, but keeps the images until Close.
func (r *Run) CloseCopy(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return removeSome(ctx, r.d, r.ID, true)
}

// KeepDownloads makes every later clean-up leave the downloaded images alone,
// because the live stack is about to use them.
func (r *Run) KeepDownloads(ctx context.Context) error {
	notes, err := imageNotes(ctx, r.d, r.ID)
	if err != nil || len(notes) == 0 {
		return err
	}
	if _, stderr, err := r.d.Run(ctx, append([]string{"volume", "rm"}, notes...)...); err != nil {
		return docker.Error("couldn't keep the downloaded images", err, stderr)
	}
	return nil
}

// Close removes everything the run created. It works even if ctx is cancelled.
func (r *Run) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	err := remove(ctx, r.d, r.ID)
	// If that failed, letting the reaper see us disappear gives it one more try.
	r.reaper.stop(err == nil)
	return err
}

// container returns the arguments for running this program in a container with
// as little access as possible. Flags can loosen that, since the last one wins.
func (r *Run) container(network string, flags []string, args ...string) []string {
	return r.containerFrom(r.helper, network, flags, args...)
}

func (r *Run) containerFrom(image, network string, flags []string, args ...string) []string {
	return slices.Concat([]string{"run"}, r.labels, []string{
		"--network", network, "--pull", "never", "--user", "65534:65534", "--read-only",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--memory", "128m",
	}, flags, []string{image}, args)
}

func validID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == 6
}

// staticProgram returns this program as the only file in a tar archive. Using
// ourselves as the helper means there is no second image to download or trust.
func staticProgram() (io.Reader, error) {
	const path = "/proc/self/exe" // still right if the file was replaced by an upgrade
	f, err := elf.Open(path)
	if err != nil {
		return nil, fmt.Errorf("couldn't read this program: %w", err)
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return nil, errors.New("this copy of rehearse depends on system libraries, so it can't run in a container; rebuild it with CGO_ENABLED=0")
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("couldn't read this program: %w", err)
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	if err := w.WriteHeader(&tar.Header{Name: "rehearse", Mode: 0o755, Size: int64(len(data))}); err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	return &buf, w.Close()
}

// A reaper is a second copy of this program that cleans up if we are killed. It
// holds one end of a pipe. The system closes our end when we die, however that
// happens, and that is its signal.
type reaper struct {
	cmd  *exec.Cmd
	pipe io.WriteCloser
}

const reaperDone = 'd'

func startReaper(id string) (*reaper, error) {
	cmd := exec.Command("/proc/self/exe", cmdReap, id)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // survives Ctrl+C and logging out
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &reaper{cmd, pipe}, nil
}

func (r *reaper) stop(done bool) {
	if done {
		r.pipe.Write([]byte{reaperDone})
	}
	r.pipe.Close()
	if done {
		r.cmd.Wait()
	}
}

func reap(d docker.Runner, id string, pipe io.Reader) int {
	if msg, _ := io.ReadAll(pipe); len(msg) > 0 && msg[0] == reaperDone {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if remove(ctx, d, id) != nil {
		return 1
	}
	return 0
}
