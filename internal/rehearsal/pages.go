package rehearsal

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/stacksandscripts/dressrehearsal/internal/stack"
)

// A health check often shows no more than that a process is running. So the
// start page of everything that serves the web is opened before and after the
// update, and one that worked before has to work after it.

// startPages finds the addresses that could be a web page: every port that a
// container opens. It returns the service behind each.
func (r *rehearsal) startPages(all []container) map[string]*service {
	pages := map[string]*service{}
	for _, c := range all {
		s := r.service(c.service())
		if s == nil || c.State.Status != "running" {
			continue
		}
		owner := r.networkOwner(s)
		if owner == nil {
			continue
		}
		for _, port := range s.ports(c) {
			pages["http://"+net.JoinHostPort(owner.name, strconv.Itoa(port))+"/"] = s
			pages["https://"+net.JoinHostPort(owner.name, strconv.Itoa(port))+"/"] = s
		}
	}
	return pages
}

// ports lists the TCP ports that the Compose file or the image says it opens.
// A long range is for something other than web pages.
func (s *service) ports(c container) []int {
	const most = 20
	open := map[int]bool{}
	for _, p := range s.published {
		if p.Protocol == "" || p.Protocol == "tcp" {
			open[p.Target] = true
		}
	}
	for exposed := range c.Config.ExposedPorts {
		number, protocol, _ := strings.Cut(exposed, "/")
		if port, err := strconv.Atoi(number); err == nil && protocol == "tcp" {
			open[port] = true
		}
	}
	ports := slices.Sorted(maps.Keys(open))
	return ports[:min(len(ports), most)]
}

// openPages returns the status of each page that gives a web answer.
func (r *rehearsal) openPages(ctx context.Context, pages map[string]*service, networkFor func(*service) string) (map[string]int, error) {
	from := map[string][]string{}
	for _, address := range slices.Sorted(maps.Keys(pages)) {
		if network := networkFor(pages[address]); network != "" && network != "none" {
			from[network] = append(from[network], address)
		}
	}
	all := map[string]int{}
	for _, network := range slices.Sorted(maps.Keys(from)) {
		statuses, err := r.run.Pages(ctx, network, from[network])
		if err != nil {
			return nil, err
		}
		maps.Copy(all, statuses)
	}
	return all, nil
}

// workingPages remembers the start pages that work before the update.
func (r *rehearsal) workingPages(ctx context.Context) error {
	all, err := r.containers(ctx)
	if err != nil {
		return err
	}
	pages, err := r.openPages(ctx, r.startPages(all), r.networkOf)
	if err != nil {
		return err
	}
	maps.DeleteFunc(pages, func(_ string, status int) bool { return status >= 500 })
	r.pages = pages
	return nil
}

// brokenPages finds start pages that worked before the update and don't now.
// One whose port is gone from the stack isn't expected to.
func (r *rehearsal) brokenPages(ctx context.Context, all []container, networkFor func(*service) string) ([]problem, error) {
	pages := r.startPages(all)
	maps.DeleteFunc(pages, func(address string, _ *service) bool { return r.pages[address] == 0 })
	if len(pages) == 0 {
		return nil, nil
	}
	now, err := r.openPages(ctx, pages, networkFor)
	if err != nil {
		return nil, err
	}
	hint := ""
	if r.settings.Migrate == nil {
		hint = "; if a separate command migrates its data, name that under migrate in " + stack.SettingsFile
	}
	var problems []problem
	for _, address := range slices.Sorted(maps.Keys(pages)) {
		name := pages[address].name
		switch status := now[address]; {
		case status == 0:
			problems = append(problems, problem{fmt.Sprintf("%s's start page worked before the update, but gives no answer after it", name), true})
		case status >= 500:
			problems = append(problems, problem{fmt.Sprintf("%s's start page worked before the update, but gives a server error after it (status %d)%s", name, status, hint), true})
		}
	}
	return problems, nil
}
