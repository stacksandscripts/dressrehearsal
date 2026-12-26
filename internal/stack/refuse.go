package stack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Refusal is a reason the stack can't be rehearsed.
type Refusal struct {
	Service string // empty when it concerns the whole stack or host
	Reason  string
}

// IsSet reports whether a service in the resolved file has a setting that does
// anything.
func (c *Config) IsSet(service, setting string) bool { return isSet(c.Services[service][setting]) }

// Host is what matters about the machine Docker runs on.
type Host struct {
	Socket  string // path of the Docker socket
	DataDir string // where Docker keeps images and volumes
}

// ReadHost describes the Docker host, or fails if it isn't this Linux machine.
func ReadHost(ctx context.Context, d docker.Runner) (*Host, error) {
	out, stderr, err := d.Run(ctx, "info", "--format", "{{json .}}")
	if err != nil {
		return nil, docker.Error("couldn't reach Docker", err, stderr)
	}
	var info struct {
		OSType, OperatingSystem, DockerRootDir string
		ServerErrors                           []string
	}
	if json.Unmarshal(out, &info) != nil {
		return nil, errors.New("couldn't understand Docker's description of itself")
	}
	if len(info.ServerErrors) > 0 {
		return nil, fmt.Errorf("couldn't reach Docker: %s", info.ServerErrors[0])
	}
	if info.OSType != "linux" || strings.Contains(info.OperatingSystem, "Docker Desktop") {
		return nil, errors.New("only Docker Engine on Linux is supported, not Docker Desktop")
	}

	// The CLI has already taken DOCKER_HOST and DOCKER_CONTEXT into account here.
	out, stderr, err = d.Run(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if err != nil {
		return nil, docker.Error("couldn't find out where Docker is running", err, stderr)
	}
	socket, local := strings.CutPrefix(strings.TrimSpace(string(out)), "unix://")
	if !local {
		return nil, errors.New("Docker is on another machine; run rehearse on that machine instead")
	}
	return &Host{Socket: socket, DataDir: info.DockerRootDir}, nil
}

// Service settings a copy can keep, drop or replace without risk. Anything not
// listed here or handled in refuseService is refused, so a setting this tool has
// never heard of can't slip through.
var knownSettings = set(
	"annotations", "attach", "blkio_config", "build", "command", "configs", "container_name",
	"cpu_count", "cpu_percent", "cpu_period", "cpu_quota", "cpu_rt_period", "cpu_rt_runtime",
	"cpu_shares", "cpus", "cpuset", "cap_drop", "depends_on", "develop", "dns", "dns_opt",
	"dns_search", "domainname", "entrypoint", "env_file", "environment", "expose", "extra_hosts",
	"group_add", "healthcheck", "hostname", "image", "init", "label_file", "labels", "links",
	"logging", "mac_address", "mem_limit", "mem_reservation", "mem_swappiness", "memswap_limit",
	"networks", "oom_kill_disable", "oom_score_adj", "pids_limit", "platform", "ports", "profiles",
	"pull_policy", "read_only", "restart", "scale", "secrets", "shm_size", "stdin_open",
	"stop_grace_period", "stop_signal", "storage_opt", "sysctls", "tmpfs", "tty", "ulimits",
	"user", "working_dir",
)

var knownTopLevel = set("name", "services", "networks", "volumes", "secrets", "configs")

var knownDeploy = set("mode", "replicas", "labels", "resources", "restart_policy")

// Refusals lists everything that stops this stack from being rehearsed.
func Refusals(p *Project, cfg *Config, s *Settings, host *Host) []Refusal {
	var all []Refusal
	for _, name := range cfg.TopLevel {
		if !knownTopLevel[name] && !strings.HasPrefix(name, "x-") {
			all = append(all, Refusal{"", fmt.Sprintf("the Compose file has a %q section, which this version doesn't know how to rehearse", name)})
		}
	}

	inUse := map[string]bool{}
	for _, c := range p.Containers {
		if _, ok := cfg.Services[c.Service]; !ok && !inUse[c.Service] {
			all = append(all, Refusal{c.Service, "has a container but is no longer in the Compose file"})
		}
		inUse[c.Service] = true
		// The live container may still have mounts that the file no longer lists.
		for _, m := range c.Mounts {
			if m.Type != "bind" {
				continue
			}
			if r := (Refusal{c.Service, refuseBind(m.Source, host)}); r.Reason != "" && !slices.Contains(all, r) {
				all = append(all, r)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[name]
		if migrates := s.Migrate != nil && s.Migrate.Service == name; !inUse[name] && isSet(svc["profiles"]) && !migrates {
			continue // an optional service nobody has turned on
		}
		for _, reason := range refuseService(svc, host, slices.Contains(s.WithoutDevices, name)) {
			if r := (Refusal{name, reason}); !slices.Contains(all, r) {
				all = append(all, r)
			}
		}
	}
	return all
}

func refuseService(svc map[string]json.RawMessage, host *Host, withoutDevices bool) []string {
	var reasons []string
	add := func(format string, args ...any) { reasons = append(reasons, fmt.Sprintf(format, args...)) }

	for _, key := range slices.Sorted(maps.Keys(svc)) {
		raw := svc[key]
		if knownSettings[key] || strings.HasPrefix(key, "x-") || !isSet(raw) {
			continue
		}
		switch key {
		case "privileged":
			add("runs as privileged, so a copy could reach the live system")
		case "cap_add":
			add("adds Linux capabilities (cap_add), which could let a copy out of its isolation")
		case "use_api_socket":
			add("has access to Docker itself, so a copy could change live containers")
		case "devices", "gpus", "device_cgroup_rules":
			if !withoutDevices {
				add("uses hardware (%s) that the live stack may be using (list it under without_devices in %s to rehearse without that)", key, SettingsFile)
			}
		case "network_mode", "pid", "ipc":
			var mode string
			if json.Unmarshal(raw, &mode) != nil || !ownNamespace(key, mode) {
				add("shares %s with the host or another container", map[string]string{
					"network_mode": "its network", "pid": "its processes", "ipc": "its memory",
				}[key])
			}
		case "uts", "userns_mode", "cgroup":
			var mode string
			if json.Unmarshal(raw, &mode) != nil || mode != "private" {
				add("shares part of the host system (%s)", key)
			}
		case "security_opt":
			var opts []string
			if json.Unmarshal(raw, &opts) != nil || slices.ContainsFunc(opts, func(o string) bool {
				return !strings.HasPrefix(o, "no-new-privileges")
			}) {
				add("changes Docker's security protections (security_opt)")
			}
		case "volumes_from", "external_links":
			add("depends on another container directly (%s)", key)
		case "deploy":
			reasons = append(reasons, refuseDeploy(raw, withoutDevices)...)
		case "volumes":
			reasons = append(reasons, refuseMounts(raw, host)...)
		default:
			add("uses %q, which this version doesn't know how to rehearse", key)
		}
	}
	return reasons
}

func ownNamespace(key, mode string) bool {
	if strings.HasPrefix(mode, "service:") {
		return true
	}
	switch key {
	case "network_mode":
		return mode == "none" || mode == "bridge"
	case "ipc":
		return mode == "private" || mode == "shareable" || mode == "none"
	}
	return false
}

func refuseDeploy(raw json.RawMessage, withoutDevices bool) []string {
	var deploy map[string]json.RawMessage
	if json.Unmarshal(raw, &deploy) != nil {
		return []string{"has deploy settings that couldn't be read"}
	}
	var reasons []string
	for _, key := range slices.Sorted(maps.Keys(deploy)) {
		if isSet(deploy[key]) && !knownDeploy[key] {
			reasons = append(reasons, fmt.Sprintf("uses a Swarm setting (deploy.%s)", key))
		}
	}
	if mode := deploy["mode"]; isSet(mode) && string(mode) != `"replicated"` {
		reasons = append(reasons, "uses a Swarm setting (deploy.mode)")
	}
	var resources struct{ Limits, Reservations map[string]json.RawMessage }
	if isSet(deploy["resources"]) && json.Unmarshal(deploy["resources"], &resources) != nil {
		return append(reasons, "has deploy.resources settings that couldn't be read")
	}
	for _, r := range []map[string]json.RawMessage{resources.Limits, resources.Reservations} {
		if !withoutDevices && (isSet(r["devices"]) || isSet(r["generic_resources"])) {
			reasons = append(reasons, "uses hardware (deploy.resources) that the live stack may be using")
		}
	}
	return reasons
}

func refuseMounts(raw json.RawMessage, host *Host) []string {
	var mounts []struct {
		Type, Source, Target string
		Bind                 struct{ Propagation string }
	}
	if json.Unmarshal(raw, &mounts) != nil {
		return []string{"has volumes that couldn't be read"}
	}
	var reasons []string
	for _, m := range mounts {
		switch m.Type {
		case "volume", "tmpfs":
		case "bind":
			if r := refuseBind(Unescape(m.Source), host); r != "" {
				reasons = append(reasons, r)
			}
			if strings.HasSuffix(m.Bind.Propagation, "shared") {
				reasons = append(reasons, fmt.Sprintf("shares mounts under %s with the host", m.Source))
			}
		default:
			reasons = append(reasons, fmt.Sprintf("has a %q mount at %s, which this version doesn't know how to rehearse", m.Type, m.Target))
		}
	}
	return reasons
}

// Sockets that give control over containers, wherever Docker itself listens.
var controlSockets = []string{"/run/docker.sock", "/run/containerd/containerd.sock", "/run/podman/podman.sock"}

func refuseBind(source string, host *Host) string {
	src := resolve(source)
	for _, s := range append([]string{host.Socket}, controlSockets...) {
		if within(resolve(s), src) {
			return fmt.Sprintf("mounts %s, which gives it control over Docker, so a copy could change live containers", source)
		}
	}
	if d := resolve(host.DataDir); within(d, src) || within(src, d) {
		return fmt.Sprintf("mounts %s, which holds Docker's own data", source)
	}
	for _, dir := range []string{"/dev", "/proc", "/sys"} {
		if within(src, dir) {
			return fmt.Sprintf("mounts %s, which is part of the live system", source)
		}
	}
	return ""
}

// resolve follows symlinks in as much of the path as exists.
func resolve(p string) string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	if parent := filepath.Dir(p); parent != p {
		return filepath.Join(resolve(parent), filepath.Base(p))
	}
	return p
}

// within reports whether path is dir or sits somewhere below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func set(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}
