//go:build integration

package sandbox

import (
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

func TestMain(m *testing.M) {
	if code, handled := Internal(os.Args[1:], os.Stdin, os.Stdout); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func start(t *testing.T) *Run {
	t.Helper()
	r, err := Start(t.Context(), docker.CLI{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(t.Context()); err != nil {
			t.Error(err)
		}
	})
	return r
}

func TestIsolatedNetworks(t *testing.T) {
	got, err := start(t).Networks(t.Context(), []string{"back", "front"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["back"] == got["front"] {
		t.Errorf("got %v", got)
	}
}

// The probe is only worth something if it notices networks that leak.
func TestProbeNoticesLeaks(t *testing.T) {
	for name, options := range map[string][]string{
		"ordinary network": nil,
		"internal only":    {"--internal"},
	} {
		if _, err := start(t).networks(t.Context(), []string{name}, options); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// The set-up check caught those. Skip it to test the probe by itself.
	for name, tc := range map[string]struct {
		options []string
		want    string
	}{
		"ordinary network": {nil, "not isolated"},
		"internal only":    {[]string{"--internal"}, "reached this machine"},
	} {
		if err := probeOnly(t, tc.options); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

func probeOnly(t *testing.T, options []string) error {
	t.Helper()
	r := start(t)
	outside, err := r.outside(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const name = "dressrehearsal-test-leaky"
	if err := r.createNetwork(t.Context(), name, options); err != nil {
		t.Fatal(err)
	}
	defer r.Close(t.Context())
	host, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	info, local, err := r.inspectNetwork(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return r.probe(t.Context(), name, info, local, outside, strconv.Itoa(host.Addr().(*net.TCPAddr).Port))
}

func TestSweepLeavesActiveRunsAlone(t *testing.T) {
	r := start(t)
	_, active, err := Sweep(t.Context(), docker.CLI{})
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0] != r.ID {
		t.Errorf("active = %v, want %s", active, r.ID)
	}
	// The same run, seen after its owner has died.
	id := "00000000beef"
	docker := docker.CLI{}
	docker.Run(t.Context(), "network", "create", "--internal", "--label", labelRun+"="+id, "--label", labelOwner+"=old-boot/x/1/1", "dr-test-stale")
	docker.Run(t.Context(), "volume", "create", "--label", labelRun+"="+id, "--label", labelOwner+"=old-boot/x/1/1", "dr-test-stale")
	cleaned, active, err := Sweep(t.Context(), docker)
	if err != nil || len(cleaned) != 1 || cleaned[0] != id || len(active) != 1 {
		t.Errorf("cleaned %v, active %v, %v", cleaned, active, err)
	}
	if out, _, _ := docker.Run(t.Context(), "volume", "ls", "--quiet", "--filter", "label="+labelRun+"="+id); len(out) > 0 {
		t.Errorf("left volume %s", out)
	}
}
