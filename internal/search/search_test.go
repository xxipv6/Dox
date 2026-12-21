package search

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAgentVersionAtLeastFullSemver(t *testing.T) {
	cases := []struct {
		v, min string
		want   bool
	}{
		{"0.6.9", "0.7.0", false},
		{"0.6.0", "0.7.0", false},
		{"0.7.0", "0.7.0", true},
		{"v0.7.0", "0.7.0", true},
		{"0.7.1", "0.7.0", true},
		{"0.10.0", "0.7.0", true},
		{"1.0.0", "0.7.0", true},
		{"0.6.99", "0.6.99", true},
		{"bad", "0.7.0", false},
	}
	for _, c := range cases {
		if got := agentVersionAtLeast(c.v, c.min); got != c.want {
			t.Errorf("agentVersionAtLeast(%q,%q)=%v want %v", c.v, c.min, got, c.want)
		}
	}
}

func TestNodeWalkerSearchesFilesOver2MiB(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "large.txt")
	prefix := make([]byte, 3*1024*1024)
	for i := range prefix {
		prefix[i] = 'a'
	}
	data := append(prefix, []byte("\nUNIQUE_NEEDLE_OVER_2M\n")...)
	if err := os.WriteFile(f, data, 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Options{})
	slot := &running{started: time.Now(), session: "local"}
	var got []Match
	n, truncated, err := m.runNode(slot, StartParams{FsSessionID: "local", Root: dir, Pattern: "UNIQUE_NEEDLE_OVER_2M"}, func(ms []Match) {
		got = append(got, ms...)
	})
	if err != nil {
		t.Fatalf("runNode: %v", err)
	}
	if truncated || n != 1 || len(got) != 1 || got[0].Line != 2 {
		t.Fatalf("n=%d truncated=%v matches=%+v", n, truncated, got)
	}
}
