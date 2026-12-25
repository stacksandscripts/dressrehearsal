package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Public addresses that answer from anywhere with an internet connection.
var internet = []string{"1.1.1.1:443", "8.8.8.8:443"}

const optionMode = "com.docker.network.bridge.gateway_mode_ipv"

// "internal" alone still lets containers reach programs on the host through the
// network's gateway address. "isolated" removes that address.
var isolation = []string{
	"--internal",
	"--opt", optionMode + "4=isolated",
	"--opt", optionMode + "6=isolated",
}

type networkInfo struct {
	ID         string `json:"Id"`
	Internal   bool
	EnableIPv6 bool
	Options    map[string]string
	IPAM       struct{ Config []struct{ Subnet string } }
}

// Networks creates one isolated network for each of the stack's networks and
// proves that nothing can get out of any of them. It returns the Docker names by
// the stack's own names. A stack without networks still gets one, so that
// isolation is always tested.
func (r *Run) Networks(ctx context.Context, names []string) (map[string]string, error) {
	return r.networks(ctx, names, isolation)
}

func (r *Run) networks(ctx context.Context, names, options []string) (map[string]string, error) {
	if len(names) == 0 {
		names = []string{"default"}
	}
	outside, err := r.outside(ctx)
	if err != nil {
		return nil, err
	}
	host, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, fmt.Errorf("couldn't open a port on this machine to test with: %w", err)
	}
	defer host.Close()
	go accept(host)
	hostPort := strconv.Itoa(host.Addr().(*net.TCPAddr).Port)

	created := map[string]string{}
	for i, name := range names {
		// Numbered, because a name from the Compose file may not suit Docker.
		full := fmt.Sprintf("dressrehearsal-%s-%d", r.ID, i)
		if err := r.createNetwork(ctx, full, options); err != nil {
			return nil, err
		}
		if err := r.prove(ctx, full, outside, hostPort); err != nil {
			return nil, fmt.Errorf("network %s: %w", name, err)
		}
		created[name] = full
	}
	return created, nil
}

func (r *Run) createNetwork(ctx context.Context, name string, options []string) error {
	_, stderr, err := r.d.Run(ctx, slices.Concat([]string{"network", "create"}, options, r.labels, []string{name})...)
	if err != nil {
		return docker.Error("couldn't create a network", err, stderr)
	}
	return nil
}

// outside starts a container on an ordinary network, to stand in for the live
// ones, and returns its address. The live containers are never contacted.
func (r *Run) outside(ctx context.Context) (string, error) {
	name := "dressrehearsal-" + r.ID + "-outside"
	if err := r.createNetwork(ctx, name, nil); err != nil {
		return "", err
	}
	ip, err := r.listener(ctx, name)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ip, helperPort), nil
}

// listener starts a container that accepts connections and returns its address.
func (r *Run) listener(ctx context.Context, network string) (string, error) {
	out, stderr, err := r.d.Run(ctx, r.container(network, []string{"--detach"}, cmdListen)...)
	if err != nil {
		return "", docker.Error("couldn't start a test container", err, stderr)
	}
	id := strings.TrimSpace(string(out))
	out, stderr, err = r.d.Run(ctx, "container", "inspect", id, "--format",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}")
	if err != nil {
		return "", docker.Error("couldn't find a test container's address", err, stderr)
	}
	ip := strings.TrimSpace(string(out))
	if _, err := netip.ParseAddr(ip); err != nil {
		return "", errors.New("a test container has no address")
	}
	return ip, nil
}

// prove checks how the network is set up, then tries to get out of it.
func (r *Run) prove(ctx context.Context, name, outside, hostPort string) error {
	info, local, err := r.inspectNetwork(ctx, name)
	if err != nil {
		return err
	}
	if err := checkSetup(info, local); err != nil {
		return err
	}
	return r.probe(ctx, name, info, local, outside, hostPort)
}

func (r *Run) inspectNetwork(ctx context.Context, name string) (networkInfo, []hostAddress, error) {
	out, stderr, err := r.d.Run(ctx, "network", "inspect", name)
	if err != nil {
		return networkInfo{}, nil, docker.Error("couldn't inspect it", err, stderr)
	}
	var infos []networkInfo
	if json.Unmarshal(out, &infos) != nil || len(infos) != 1 {
		return networkInfo{}, nil, errors.New("couldn't understand Docker's description of it")
	}
	local, err := hostAddresses()
	if err != nil {
		return networkInfo{}, nil, fmt.Errorf("couldn't list this machine's addresses: %w", err)
	}
	return infos[0], local, nil
}

// probe tries every way out of the network from a container on it.
func (r *Run) probe(ctx context.Context, name string, info networkInfo, local []hostAddress, outside, hostPort string) error {
	// Without something that should answer, silence could just mean the network
	// or the probe is broken.
	peer, err := r.listener(ctx, name)
	if err != nil {
		return err
	}
	inside := net.JoinHostPort(peer, helperPort)
	forbidden := slices.Concat(internet, []string{outside}, hostTargets(info, local, peer, hostPort))

	out, stderr, err := r.d.Run(ctx, r.container(name, []string{"--rm"}, slices.Concat([]string{cmdProbe, inside}, forbidden)...)...)
	if err != nil {
		return docker.Error("the isolation test couldn't run", err, stderr)
	}
	var res probeResult
	if json.Unmarshal(out, &res) != nil {
		return errors.New("the isolation test gave no answer")
	}
	return judge(res, inside, outside)
}

func judge(res probeResult, inside, outside string) error {
	if !slices.Contains(res.Reached, inside) {
		return errors.New("the isolation test proved nothing, because containers on the network couldn't reach each other")
	}
	for _, t := range res.Reached {
		switch {
		case t == inside:
		case t == outside:
			return errors.New("not isolated: a container on it reached a container outside it")
		case slices.Contains(internet, t):
			return errors.New("not isolated: a container on it reached the internet")
		default:
			return errors.New("not isolated: a container on it reached this machine")
		}
	}
	if res.DefaultRoute {
		return errors.New("not isolated: it has a route to the outside")
	}
	if res.Resolved {
		return errors.New("not isolated: a container on it could look up internet names")
	}
	return nil
}

type hostAddress struct {
	device string
	ip     netip.Addr
}

func hostAddresses() ([]hostAddress, error) {
	devices, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var all []hostAddress
	for _, dev := range devices {
		addrs, err := dev.Addrs()
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil && !p.Addr().IsLoopback() {
				all = append(all, hostAddress{dev.Name, p.Addr().Unmap()})
			}
		}
	}
	return all, nil
}

// checkSetup confirms that Docker did what was asked. Older versions ignore
// options they don't know, and firewalls could hide that from the probe.
func checkSetup(n networkInfo, local []hostAddress) error {
	if !n.Internal || n.Options[optionMode+"4"] != "isolated" || n.EnableIPv6 {
		return errors.New("Docker didn't create it as an isolated network")
	}
	if len(n.IPAM.Config) == 0 {
		return errors.New("Docker gave it no address range")
	}
	for _, c := range n.IPAM.Config {
		subnet, err := netip.ParsePrefix(c.Subnet)
		if err != nil {
			return errors.New("couldn't understand its address range")
		}
		for _, a := range local {
			if subnet.Contains(a.ip) {
				return errors.New("this machine is reachable from inside it, so Docker is probably too old to isolate networks; update Docker Engine")
			}
		}
	}
	return nil
}

// hostTargets lists every way a container might address this machine.
func hostTargets(n networkInfo, local []hostAddress, peer, port string) []string {
	var targets []string
	for _, a := range local {
		if !a.ip.IsLinkLocalUnicast() {
			targets = append(targets, net.JoinHostPort(a.ip.String(), port))
		} else if len(n.ID) >= 12 && a.device == "br-"+n.ID[:12] {
			// Only meaningful on the bridge that belongs to this network.
			targets = append(targets, net.JoinHostPort(a.ip.WithZone("eth0").String(), port))
		}
	}
	// Docker's usual gateway address, in case the bridge isn't visible from here.
	// If a container has been given it, there is no gateway using it.
	for _, c := range n.IPAM.Config {
		if subnet, err := netip.ParsePrefix(c.Subnet); err == nil {
			if gw := subnet.Masked().Addr().Next().String(); gw != peer {
				targets = append(targets, net.JoinHostPort(gw, port))
			}
		}
	}
	slices.Sort(targets)
	return slices.Compact(targets)
}
