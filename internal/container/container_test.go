package container

import (
	"reflect"
	"testing"
)

func TestParseRowTrimsAndSplitsNames(t *testing.T) {
	c, ok := parseRow(" abc123def456\tweb,web-alias\tnginx:latest\t Up 2 hours (healthy) ", false)
	if !ok {
		t.Fatal("parseRow failed")
	}
	if c.ID != "abc123def456" || c.Name != "web" || c.Image != "nginx:latest" || c.State != "running" || c.Health != "healthy" {
		t.Fatalf("parsed = %+v", c)
	}
	legacy, ok := parseRow("id1\tname\timage", true)
	if !ok || legacy.Name != "name" || legacy.Image != "image" || legacy.State != "other" {
		t.Fatalf("legacy = %+v ok=%v", legacy, ok)
	}
}

func TestClassifyShellProbe(t *testing.T) {
	cases := []struct {
		raw, reason string
	}{
		{`exec: "bash": executable file not found in $PATH`, "no-shell"},
		{"Error response from daemon: Container abc is not running", "container-gone"},
		{"OCI runtime exec failed: exec failed: permission denied", "exec-denied"},
		{"something odd", "error"},
	}
	for _, c := range cases {
		if reason, _ := classifyShellProbe(c.raw); reason != c.reason {
			t.Errorf("classifyShellProbe(%q)=%s want %s", c.raw, reason, c.reason)
		}
	}
}

func TestNestedArgvAndPrefixArgs(t *testing.T) {
	got := nestedArgv([]string{"A", "B"}, []string{"/usr/bin/docker", "rtA"}, []string{"rtB", "ps"}, false)
	want := []string{"/usr/bin/docker", "exec", "-i", "A", "rtA", "exec", "-i", "B", "rtB", "ps"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("nestedArgv=%v want %v", got, want)
	}
	m := NewManager(Options{})
	m.setBinary("s1", "/usr/bin/docker")
	m.setNested("s1", []string{"A"}, nestedRuntime{binary: "rtA", runtime: "docker"})
	m.setNested("s1", []string{"A", "B"}, nestedRuntime{binary: "rtB", runtime: "docker"})
	prefix, err := m.prefixArgs("s1", []string{"A", "B"})
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := []string{"/usr/bin/docker", "exec", "-i", "A", "rtA", "exec", "-i", "B", "rtB"}
	if !reflect.DeepEqual(prefix, wantPrefix) {
		t.Fatalf("prefix=%v want %v", prefix, wantPrefix)
	}
	if shouldDowngradeFormat("template: does not exist") != true {
		t.Fatal("expected downgrade")
	}
	if shouldDowngradeFormat("permission denied") {
		t.Fatal("unexpected downgrade")
	}
}
