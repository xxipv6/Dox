//go:build !windows

package localpty

import (
	"strings"
	"testing"
)

func TestBuildEnvDefaultsTermWithExtra(t *testing.T) {
	t.Setenv("TERM", "")
	shellEnvMu.Lock()
	shellEnvCached = nil
	shellEnvFailures = 0
	shellEnvMu.Unlock()
	env := buildEnv(map[string]string{"ZDOTDIR": "/tmp/dox zdotdir"})
	term, zdot := "", ""
	termCount := 0
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case strings.EqualFold(k, "TERM"):
			termCount++
			term = v
		case k == "ZDOTDIR":
			zdot = v
		}
	}
	if term == "" || termCount != 1 {
		t.Fatalf("TERM = %q (count %d), want a non-empty single entry", term, termCount)
	}
	if zdot != "/tmp/dox zdotdir" {
		t.Fatalf("ZDOTDIR = %q, want extra env preserved", zdot)
	}
}