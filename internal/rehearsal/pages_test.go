package rehearsal

import (
	"slices"
	"testing"
)

func TestPorts(t *testing.T) {
	var c container
	c.Config.ExposedPorts = map[string]struct{}{"3000/tcp": {}, "53/udp": {}, "80/tcp": {}}
	s := &service{published: []port{{80, "tcp"}, {443, ""}, {5353, "udp"}}}
	if got := s.ports(c); !slices.Equal(got, []int{80, 443, 3000}) {
		t.Errorf("got %v", got)
	}
	for i := range 100 {
		s.published = append(s.published, port{20000 + i, "udp"}, port{10000 + i, "tcp"})
	}
	if got := s.ports(c); len(got) != 20 || got[0] != 80 {
		t.Errorf("a long range wasn't cut off: %v", got)
	}
}
