package rehearsal

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMerge(t *testing.T) {
	got := merge("2026-01-01T00:00:01.000000000Z a\n2026-01-01T00:00:03.000000000Z c\n", "2026-01-01T00:00:02.000000000Z b")
	const want = "2026-01-01T00:00:01.000000000Z a\n2026-01-01T00:00:02.000000000Z b\n2026-01-01T00:00:03.000000000Z c\n"
	if got != want {
		t.Errorf("got %q", got)
	}
}

func TestPrune(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	add := func(name string, age int) {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		at := now.Add(-time.Duration(age) * time.Hour)
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for i := range keepRuns + 2 {
		add(fmt.Sprintf("%012x", i), i)
	}
	add("mine", 1000)
	prune(root)
	left, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != keepRuns+1 {
		t.Errorf("%d folders left", len(left))
	}
	for _, name := range []string{"mine", fmt.Sprintf("%012x", 0), fmt.Sprintf("%012x", keepRuns-1)} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Errorf("removed %s", name)
		}
	}
}
