package rehearsal

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// An app can answer its health check and show a page while it is still migrating
// its data. What gives that away is that the copy, which nobody uses, keeps a
// processor busy. So an update only counts as working once that has settled.

const (
	busyFrom  = 20.0 // percent of one processor
	busyTimes = 3.0  // compared with the version before the update
)

// sample is how hard each service worked at one moment, in percent of one
// processor.
type sample struct {
	at  time.Time
	cpu map[string]float64
}

// load asks Docker how hard the running containers work. It returns false if it
// couldn't, such as when one stops at that moment.
func (r *rehearsal) load(ctx context.Context, all []container) (sample, bool) {
	args := []string{"stats", "--no-stream", "--no-trunc", "--format", "{{.ID}} {{.CPUPerc}}"}
	names := map[string]string{}
	for _, c := range all {
		if c.State.Status == "running" {
			names[c.ID] = c.service()
			args = append(args, c.ID)
		}
	}
	s := sample{at: time.Now(), cpu: map[string]float64{}}
	if len(names) == 0 {
		return s, true // without names, Docker would list every container
	}
	out, _, err := r.d.Run(ctx, args...)
	if err != nil {
		return s, false
	}
	s.at = time.Now() // measuring takes a couple of seconds
	read := 0
	for line := range strings.Lines(string(out)) {
		id, percent, _ := strings.Cut(strings.TrimSpace(line), " ")
		cpu, err := strconv.ParseFloat(strings.TrimSuffix(percent, "%"), 64)
		if err != nil || names[id] == "" {
			return s, false
		}
		s.cpu[names[id]] = max(s.cpu[names[id]], cpu)
		read++
	}
	return s, read == len(names)
}

// typical returns the median load of each service since a moment. One short
// burst, such as a scheduled job, doesn't change it much.
func typical(samples []sample, since time.Time) map[string]float64 {
	each := map[string][]float64{}
	for _, s := range samples {
		if s.at.Before(since) {
			continue
		}
		for name, cpu := range s.cpu {
			each[name] = append(each[name], cpu)
		}
	}
	middle := map[string]float64{}
	for name, all := range each {
		slices.Sort(all)
		middle[name] = all[len(all)/2]
	}
	return middle
}

// stillBusy describes the services that work much harder than they did before
// the update.
func stillBusy(before, now map[string]float64) []problem {
	var problems []problem
	for _, name := range slices.Sorted(maps.Keys(now)) {
		if now[name] >= busyFrom && now[name] >= busyTimes*before[name] {
			problems = append(problems, problem{text: fmt.Sprintf(
				"%s was still working hard when time ran out (%.0f%% of a processor, %.0f%% before the update), so it may not have finished migrating its data; a longer timeout in rehearse.yml gives it more time",
				name, now[name], before[name])})
		}
	}
	return problems
}
