package adapter

import (
	"strings"
	"testing"
)

func TestSQLWakeTokenUsesExactProjectedBytes(t *testing.T) {
	for _, size := range []int{31, 32, 4096, 4097} {
		if sqlWakeToken(strings.Repeat("!", size)) != (size == 32 || size == 4096) {
			t.Fatalf("length %d", size)
		}
	}
	raw := []byte(strings.Repeat("~", 32))
	for _, pos := range []int{0, 16, len(raw) - 1} {
		for b := 0; b <= 255; b++ {
			raw[pos] = byte(b)
			if sqlWakeToken(string(raw)) != (b >= 33 && b <= 126) {
				t.Fatalf("byte %d at %d", b, pos)
			}
		}
		raw[pos] = '~'
	}
}
