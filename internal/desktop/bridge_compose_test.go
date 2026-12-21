package desktop

import (
	"strings"
	"testing"
)

func TestComposeBatcherKeepsUTF8AcrossChunks(t *testing.T) {
	var out strings.Builder
	b := newComposeBatcher(func(s string) { out.WriteString(s) })
	raw := []byte("中文😀结尾\n")
	// Feed one byte at a time so every multi-byte rune spans chunk boundaries.
	for i := range raw {
		b.push(raw[i : i+1])
		if i%3 == 0 {
			b.flush()
		}
	}
	b.finish()
	if out.String() != string(raw) {
		t.Fatalf("got %q want %q", out.String(), string(raw))
	}
	if strings.ContainsRune(out.String(), '\ufffd') {
		t.Fatalf("replacement rune leaked: %q", out.String())
	}
}
