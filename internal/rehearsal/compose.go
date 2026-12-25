package rehearsal

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/sandbox"
	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// Settings that the copy keeps as they are.
var kept = []string{
	"cap_drop", "command", "configs", "cpu_count", "cpu_percent", "cpu_period", "cpu_quota", "cpus", "cpuset",
	"domainname", "entrypoint", "environment", "expose", "extra_hosts", "group_add", "healthcheck", "hostname",
	"init", "ipc", "mem_limit", "mem_reservation", "mem_swappiness", "memswap_limit", "pid", "pids_limit",
	"platform", "read_only", "scale", "secrets", "security_opt", "shm_size", "stdin_open", "stop_grace_period",
	"stop_signal", "storage_opt", "sysctls", "tmpfs", "tty", "ulimits", "user", "userns_mode", "uts", "cgroup",
	"working_dir",
}

// Settings that the copy does without or gets its own version of. Anything in
// neither list stops the rehearsal, so nothing is dropped without notice.
var replaced = []string{
	"annotations", "attach", "blkio_config", "build", "container_name", "cpu_rt_period", "cpu_rt_runtime",
	"cpu_shares", "depends_on", "deploy", "develop", "device_cgroup_rules", "devices", "dns", "dns_opt",
	"dns_search", "env_file", "gpus", "image", "label_file", "labels", "links", "logging", "mac_address",
	"network_mode", "networks", "oom_kill_disable", "oom_score_adj", "ports", "profiles", "pull_policy",
	"restart", "volumes",
}

// place is where the copy finds a source.
type place struct {
	volume, subpath string
	path            string // on the host, for a folder that is read as it is
	skip            bool   // a socket or device
}

// world is everything outside the services that a copy refers to.
type world struct {
	project  string // name of the live project
	labels   map[string]string
	networks map[string]string // Docker's names by the stack's own
	places   map[sandbox.Source]place
	fresh    map[string]string // volumes by "service:/path", for storage nothing else uses
	secrets  json.RawMessage
	configs  json.RawMessage
}

type object = map[string]any

// compose builds the Compose file for the copy. It holds secrets, so it is only
// ever passed to Compose through a pipe.
func (w *world) compose(services []*service, updated bool) ([]byte, error) {
	names := map[string]bool{}
	for _, s := range services {
		if updated || !s.change.Added {
			names[s.name] = true
		}
	}
	out, volumes := object{}, object{}
	for _, s := range services {
		if !names[s.name] {
			continue
		}
		o, err := w.service(s, updated, names, volumes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.name, err)
		}
		out[s.name] = o
	}
	networks := object{}
	for name, full := range w.networks {
		networks[name] = object{"name": full, "external": true}
	}
	file := object{"services": out, "networks": networks, "volumes": volumes}
	for section, raw := range map[string]json.RawMessage{"secrets": w.secrets, "configs": w.configs} {
		if len(raw) == 0 {
			continue
		}
		if err := checkFiles(section, raw); err != nil {
			return nil, err
		}
		file[section] = raw
	}
	return json.Marshal(file)
}

// checkFiles makes sure secrets and configs only bring ordinary files with them.
// Compose mounts whatever they name, and that could be a socket.
func checkFiles(section string, raw json.RawMessage) error {
	var all map[string]struct {
		File     string
		External any
	}
	if json.Unmarshal(raw, &all) != nil {
		return fmt.Errorf("couldn't read the %s section", section)
	}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		e := all[name]
		if e.External != nil && e.External != false {
			return fmt.Errorf("%s %s is external, which only works with Swarm", section, name)
		}
		if e.File == "" {
			continue
		}
		if info, err := os.Stat(stack.Unescape(e.File)); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%s %s: %s isn't a file that can be read here", section, name, e.File)
		}
	}
	return nil
}

// injectedFiles lists the files that secrets and configs name.
func injectedFiles(sections ...json.RawMessage) []string {
	var files []string
	for _, raw := range sections {
		var all map[string]struct{ File string }
		if len(raw) == 0 || json.Unmarshal(raw, &all) != nil {
			continue
		}
		for _, e := range all {
			if e.File != "" {
				files = append(files, stack.Unescape(e.File))
			}
		}
	}
	return files
}

func (w *world) service(s *service, updated bool, present map[string]bool, volumes object) (object, error) {
	o := object{}
	for key, raw := range s.settings {
		switch {
		case slices.Contains(kept, key):
			if string(raw) != "null" {
				o[key] = raw
			}
		case !slices.Contains(replaced, key) && !strings.HasPrefix(key, "x-"):
			return nil, fmt.Errorf("uses %q, which this version doesn't know how to copy", key)
		}
	}

	image, mounts := s.beforeImage, s.before
	if updated {
		image, mounts = s.afterImage, s.after
	}
	if image == "" {
		return nil, errors.New("it isn't clear which image to use")
	}
	o["image"], o["pull_policy"] = image, "never"

	labels := object{"traefik.enable": "false", "com.centurylinklabs.watchtower.enable": "false"}
	for k, v := range w.labels {
		labels[k] = v
	}
	o["labels"] = labels
	// A remote log service must not hear from the copy.
	o["logging"] = object{"driver": "json-file", "options": object{"max-size": "10m", "max-file": "2"}}
	// The live stack comes first. If memory runs out, the copy goes first.
	o["cpu_shares"], o["oom_score_adj"] = 128, 1000

	var errs []error
	read := func(key string, into any) {
		if !s.read(key, into) {
			errs = append(errs, fmt.Errorf("couldn't read its %s setting", key))
		}
	}

	var restart string
	var deploy struct {
		Replicas      *int
		RestartPolicy *struct{ Condition string } `json:"restart_policy"`
		Resources     struct{ Limits map[string]json.RawMessage }
	}
	read("restart", &restart)
	read("deploy", &deploy)
	if policy := deploy.RestartPolicy; policy != nil && restart == "" {
		if restart = "always"; policy.Condition == "none" {
			restart = "no"
		}
	}
	// Never "always", because then the copy would come back after a reboot.
	if o["restart"] = "no"; restart != "" && restart != "no" {
		o["restart"] = "on-failure:10"
	}
	limits := object{}
	for _, key := range []string{"cpus", "memory", "pids"} {
		if raw, ok := deploy.Resources.Limits[key]; ok {
			limits[key] = raw
		}
	}
	d := object{"resources": object{"limits": limits}}
	if deploy.Replicas != nil {
		d["replicas"] = *deploy.Replicas
	}
	o["deploy"] = d

	if !s.withoutDevice && (isUsed(s.settings["devices"]) || isUsed(s.settings["gpus"])) {
		return nil, errors.New("uses hardware")
	}

	var dependsOn map[string]json.RawMessage
	var links []string
	read("depends_on", &dependsOn)
	read("links", &links)
	maps.DeleteFunc(dependsOn, func(name string, _ json.RawMessage) bool { return !present[name] })
	links = slices.DeleteFunc(links, func(link string) bool {
		name, _, _ := strings.Cut(link, ":")
		return !present[name]
	})
	if len(dependsOn) > 0 {
		o["depends_on"] = dependsOn
	}
	if len(links) > 0 {
		o["links"] = links
	}

	mode, err := s.networkMode()
	errs = append(errs, err)
	if mode != "" {
		o["network_mode"] = mode
	} else {
		networks, err := w.serviceNetworks(s)
		errs = append(errs, err)
		o["networks"] = networks
	}

	var list []any
	for _, m := range mounts {
		if m.tmpfs != nil {
			var t object
			if json.Unmarshal(m.tmpfs, &t) != nil {
				return nil, errors.New("couldn't read its volumes")
			}
			t["target"] = escape(m.target)
			list = append(list, t)
			continue
		}
		p := place{volume: w.fresh[s.name+":"+m.target]}
		if (m.source != sandbox.Source{}) {
			p = w.places[m.source]
		}
		switch {
		case p.skip:
		case p.path != "":
			list = append(list, object{"type": "bind", "source": escape(p.path), "target": escape(m.target), "read_only": true,
				"bind": object{"create_host_path": false}})
		case p.volume != "":
			options := object{"nocopy": m.noCopy}
			if sub := path.Join(p.subpath, m.subpath); sub != "" && sub != "." {
				options["subpath"] = escape(sub)
			}
			volumes[p.volume] = object{"name": p.volume, "external": true}
			list = append(list, object{"type": "volume", "source": p.volume, "target": escape(m.target),
				"read_only": m.readOnly, "volume": options})
		default:
			return nil, fmt.Errorf("nothing was prepared for its storage at %s", m.target)
		}
	}
	if len(list) > 0 {
		o["volumes"] = list
	}
	return o, errors.Join(errs...)
}

// networkMode returns the mode the copy should use, or nothing if the service is
// on ordinary networks. Docker's shared bridge is replaced by an isolated one.
func (s *service) networkMode() (string, error) {
	var mode string
	if !s.read("network_mode", &mode) {
		return "", errors.New("couldn't read its network_mode setting")
	}
	if mode == "bridge" {
		mode = ""
	}
	return mode, nil
}

func (w *world) serviceNetworks(s *service) (object, error) {
	var configured map[string]*struct{ Aliases []string }
	var containerName string
	if !s.read("networks", &configured) || !s.read("container_name", &containerName) {
		return nil, errors.New("couldn't read its network settings")
	}
	if len(configured) == 0 {
		configured = map[string]*struct{ Aliases []string }{defaultNetwork: nil}
	}
	out := object{}
	for name, n := range configured {
		if w.networks[name] == "" {
			return nil, fmt.Errorf("no isolated network stands in for %q", name)
		}
		var aliases []string
		if n != nil {
			aliases = n.Aliases
		}
		// Other services may use the live container's name to reach it.
		if containerName != "" {
			aliases = append(aliases, containerName)
		} else if s.count == 1 {
			aliases = append(aliases, w.project+"-"+s.name+"-1")
		}
		out[name] = object{}
		if len(aliases) > 0 {
			out[name] = object{"aliases": aliases}
		}
	}
	return out, nil
}

const defaultNetwork = "default"

// networkNames lists the networks that the copy needs.
func networkNames(services []*service, cfg *stack.Config) []string {
	names := slices.Clone(cfg.Networks)
	for _, s := range services {
		var configured map[string]any
		mode, _ := s.networkMode()
		if s.read("networks", &configured); mode == "" && len(configured) == 0 {
			names = append(names, defaultNetwork)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// escape protects dollar signs, which Compose would take for a variable. Values
// from the resolved file already have this.
func escape(s string) string { return strings.ReplaceAll(s, "$", "$$") }

func isUsed(raw json.RawMessage) bool {
	return len(raw) > 0 && !slices.Contains([]string{"null", "[]", "{}", `""`}, string(raw))
}
