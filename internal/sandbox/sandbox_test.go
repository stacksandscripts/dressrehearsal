package sandbox

import (
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/stacksandscripts/dressrehearsal/internal/copier"
)

func TestOwnerGone(t *testing.T) {
	me, err := self()
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := parseOwner(me.String()); !ok || o != me {
		t.Fatalf("%q did not survive a round trip: %+v", me, o)
	}
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	with := func(edit func(*owner)) owner { o := me; edit(&o); return o }
	for name, tc := range map[string]struct {
		o    owner
		want bool
	}{
		"still running":        {me, false},
		"finished":             {with(func(o *owner) { o.pid = child.Process.Pid }), true},
		"process ID reused":    {with(func(o *owner) { o.start = "1" }), true},
		"before a reboot":      {with(func(o *owner) { o.boot = "earlier" }), true},
		"in another container": {with(func(o *owner) { o.pidNS = "pid:[1]"; o.pid = child.Process.Pid }), false},
	} {
		if got := tc.o.gone(me); got != tc.want {
			t.Errorf("%s: gone = %v, want %v", name, got, tc.want)
		}
	}
	for _, bad := range []string{"", "a/b/c/d", "a/b/-1/d", "a/b/0/d"} {
		if _, ok := parseOwner(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := startTime(os.Getppid()); err != nil {
		t.Error(err)
	}
}

func TestJudge(t *testing.T) {
	const in, out = "10.0.0.2:7777", "10.9.0.2:7777"
	for name, tc := range map[string]struct {
		res  probeResult
		want string
	}{
		"isolated":      {probeResult{Reached: []string{in}}, ""},
		"proves little": {probeResult{}, "proved nothing"},
		"container":     {probeResult{Reached: []string{in, out}}, "outside it"},
		"internet":      {probeResult{Reached: []string{internet[0], in}}, "the internet"},
		"host":          {probeResult{Reached: []string{in, "10.0.0.1:4000"}}, "this machine"},
		"route":         {probeResult{Reached: []string{in}, DefaultRoute: true}, "route"},
		"names":         {probeResult{Reached: []string{in}, Resolved: true}, "names"},
	} {
		err := judge(tc.res, in, out)
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: got %v, want something about %q", name, err, tc.want)
		}
	}
}

func TestDefaultRoute(t *testing.T) {
	const (
		header = "Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n"
		local  = "eth0 000012AC 00000000 0001 0 0 0 0000FFFF 0 0 0\n"
		out4   = "eth0 00000000 010012AC 0003 0 0 0 00000000 0 0 0\n"
	)
	zeros := strings.Repeat("0", 32)
	v6 := func(dev string) string {
		return zeros + " 00 " + zeros + " 00 " + zeros + " ffffffff 00000001 00000000 00200200 " + dev + "\n"
	}
	if defaultRoute(header+local, v6("lo")) {
		t.Error("found a way out of an isolated network")
	}
	if !defaultRoute(header+local+out4, "") || !defaultRoute(header+local, v6("eth0")) {
		t.Error("missed a way out")
	}
}

func TestNetworkSetup(t *testing.T) {
	good := func() networkInfo {
		n := networkInfo{ID: "0123456789abcdef", Internal: true, Options: map[string]string{optionMode + "4": "isolated"}}
		n.IPAM.Config = append(n.IPAM.Config, struct{ Subnet string }{"172.20.0.0/16"})
		return n
	}
	lan := hostAddress{"eth0", netip.MustParseAddr("192.168.1.5")}
	bridge := hostAddress{"br-0123456789ab", netip.MustParseAddr("fe80::1")}
	other := hostAddress{"br-ffffffffffff", netip.MustParseAddr("fe80::2")}
	gateway := hostAddress{"br-0123456789ab", netip.MustParseAddr("172.20.0.1")}

	if err := checkSetup(good(), []hostAddress{lan, bridge}); err != nil {
		t.Error(err)
	}
	if checkSetup(good(), []hostAddress{lan, gateway}) == nil {
		t.Error("accepted a network this machine is on")
	}
	plain := good()
	plain.Internal = false
	if checkSetup(plain, nil) == nil {
		t.Error("accepted a network that isn't internal")
	}

	got := hostTargets(good(), []hostAddress{lan, bridge, other}, "172.20.0.2", "99")
	want := []string{"172.20.0.1:99", "192.168.1.5:99", "[fe80::1%eth0]:99"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := hostTargets(good(), nil, "172.20.0.1", "99"); len(got) != 0 {
		t.Errorf("a container's own address was treated as this machine: %v", got)
	}
}

func TestGroup(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(dir+"/a/b", 0o755)
	os.MkdirAll(dir+"/ab", 0o755)
	os.WriteFile(dir+"/a/f", nil, 0o600)
	p := func(s string) Source { return Source{Path: dir + s} }

	where := map[Source]Copied{}
	got, err := group([]Source{p("/a/b"), {Volume: "v"}, p("/a"), p("/a/f"), p("/ab"), {Volume: "v"}}, where)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Source{{Volume: "v"}, p("/a"), p("/ab")}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if _, err := group([]Source{p("/missing")}, map[Source]Copied{}); err == nil {
		t.Error("accepted a folder that doesn't exist")
	}
}

func TestEnoughRoom(t *testing.T) {
	const gb = 1 << 30
	for _, tc := range []struct {
		need, free, total int64
		ok                bool
	}{
		{1 * gb, 7 * gb, 20 * gb, true},
		{3 * gb, 7 * gb, 20 * gb, false},     // would leave less than 5 GB
		{10 * gb, 50 * gb, 1000 * gb, false}, // would leave less than a tenth
		{0, 1 * gb, 20 * gb, false},
	} {
		if err := enoughRoom(tc.need, tc.free, tc.total); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	for n, want := range map[int64]string{12: "12 bytes", 1500: "1.5 KB", 999_999: "1.0 MB", 4_200_000_000: "4.2 GB"} {
		if got := Size(n); got != want {
			t.Errorf("Size(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestMountFlagKeepsOddPaths(t *testing.T) {
	got := mountFlag([]string{"type=bind", `src=/a, "b"`})
	if want := `type=bind,"src=/a, ""b"""`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestServing(t *testing.T) {
	data := Source{Path: "/srv/app"}
	pg := copier.Postgres{Folder: "db/pg", ServerPath: "/var/lib/postgresql/data/pg"}
	c := func(id string, running bool, source Source, at string) Container {
		return Container{ID: id, Running: running, Mounts: []Mount{{source, at}}}
	}
	got := serving([]Container{
		c("stopped", false, Source{Path: "/srv/app/db"}, "/var/lib/postgresql/data"),
		c("server", true, Source{Path: "/srv/app/db"}, "/var/lib/postgresql/data"),
		c("backup", true, data, "/backup"),
		c("unrelated", true, Source{Volume: "v"}, "/var/lib/postgresql/data"),
	}, data, pg)
	if len(got) != 1 || got[0].ID != "server" {
		t.Errorf("got %+v", got)
	}
	v := Source{Volume: "v"}
	if got := serving([]Container{c("server", true, v, "/data")}, v, copier.Postgres{Folder: ".", ServerPath: "/data/"}); len(got) != 1 {
		t.Errorf("volume: got %+v", got)
	}
}
