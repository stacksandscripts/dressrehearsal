package rehearsal

import (
	"testing"
	"time"
)

func TestStillBusy(t *testing.T) {
	for _, c := range []struct {
		before, now float64
		busy        bool
	}{
		{0.3, 96, true}, {0, 20, true}, {0.3, 19, false}, {50, 100, false}, {30, 95, true}, {90, 90, false},
	} {
		got := stillBusy(map[string]float64{"app": c.before}, map[string]float64{"app": c.now})
		if (len(got) > 0) != c.busy {
			t.Errorf("%v%% before and %v%% now: %v", c.before, c.now, got)
		}
		if len(got) > 0 && got[0].broken {
			t.Error("being busy doesn't show that the app is broken")
		}
	}
	if len(stillBusy(nil, map[string]float64{"new": 80})) == 0 {
		t.Error("a new service has no load to compare with, and still counts")
	}
}

func TestTypicalLoad(t *testing.T) {
	start := time.Now()
	var samples []sample
	for i, cpu := range []float64{100, 100, 100, 1, 2, 90, 1, 2} {
		samples = append(samples, sample{start.Add(time.Duration(i) * time.Second), map[string]float64{"app": cpu}})
	}
	if got := typical(samples, start.Add(3*time.Second))["app"]; got != 2 {
		t.Errorf("got %v, want the work before that moment and the short burst left out", got)
	}
	if got := typical(samples, start.Add(time.Minute)); len(got) != 0 {
		t.Errorf("got %v from no samples", got)
	}
}
