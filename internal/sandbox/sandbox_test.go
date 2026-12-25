package sandbox

import (
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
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
