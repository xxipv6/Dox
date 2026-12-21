//go:build !windows

package localpty

import "testing"

func TestFishQuote(t *testing.T) {
	got := fishQuote(`/Users/a/Library/Application Support/dox/it's \x.fish`)
	want := `'/Users/a/Library/Application Support/dox/it\'s \\x.fish'`
	if got != want {
		t.Fatalf("fishQuote = %s, want %s", got, want)
	}
}