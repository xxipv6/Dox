package urlpolicy

import "testing"

func TestAllowed(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"https://example.com", true},
		{"http://example.com/a?b=1", true},
		{"HTTPS://EXAMPLE.COM/x", true},
		{"file:///C:/Windows/System32/calc.exe", false},
		{"javascript:alert(1)", false},
		{"mailto:a@b.com", false},
		{"ssh://user@host", false},
		{"//example.com/x", false},
		{"/relative/path", false},
		{"https://", false},
		{"", false},
		{"http://[::1]:8080/ok", true},
	}
	for _, c := range cases {
		if got := Allowed(c.in); got != c.want {
			t.Errorf("Allowed(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
