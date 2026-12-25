package sandbox

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// owner identifies the process behind a run. It is stored as a label on
// everything the run creates, so any user's rehearse can tell whether the run is
// still going. A lock file would only be visible to the user who made it.
type owner struct {
	boot  string // changes at every reboot
	pidNS string // process IDs only mean something inside one namespace
	pid   int
	start string // tells apart two processes that had the same ID
}

func self() (owner, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return owner{}, err
	}
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return owner{}, err
	}
	start, err := startTime(os.Getpid())
	if err != nil {
		return owner{}, err
	}
	return owner{strings.TrimSpace(string(boot)), ns, os.Getpid(), start}, nil
}

func (o owner) String() string {
	return fmt.Sprintf("%s/%s/%d/%s", o.boot, o.pidNS, o.pid, o.start)
}

func parseOwner(s string) (owner, bool) {
	f := strings.Split(s, "/")
	if len(f) != 4 {
		return owner{}, false
	}
	pid, err := strconv.Atoi(f[2])
	return owner{f[0], f[1], pid, f[3]}, err == nil && pid > 0
}

// gone reports whether the owner has certainly stopped. When in doubt it says
// no, because deleting a rehearsal that is still going is worse than leaving
// something behind.
func (o owner) gone(me owner) bool {
	if o.boot != me.boot {
		return true
	}
	if o.pidNS != me.pidNS {
		return false
	}
	if errors.Is(syscall.Kill(o.pid, 0), syscall.ESRCH) {
		return true
	}
	start, err := startTime(o.pid)
	return err == nil && start != o.start
}

// startTime returns when a process started, in clock ticks since boot.
func startTime(pid int) (string, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	// The command name is in brackets and can itself contain spaces or brackets.
	_, rest, _ := strings.Cut(string(stat[strings.LastIndexByte(string(stat), ')')+1:]), " ")
	f := strings.Fields(rest)
	if len(f) < 20 {
		return "", errors.New("unexpected format in /proc")
	}
	return f[19], nil // field 22 of the line
}
