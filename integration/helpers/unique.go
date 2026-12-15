package helpers

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"
)

// uniqueMaxLen is the Postgres identifier limit; names stay within it.
const uniqueMaxLen = 63

// UniqueName returns "<sanitized prefix>_<32 lowercase hex>" for the row
// values, names, registry names and roles a test creates, so tests running in
// parallel (and packages running at the same time) never collide.
// The prefix is lowercased and every char outside [a-z0-9_] becomes '_'. The
// result matches ^[a-z0-9_]+$ and is at most 63 bytes (the prefix is truncated).
func UniqueName(t testing.TB, prefix string) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("unique name: %v", err)
	}
	suffix := hex.EncodeToString(b[:])
	p := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return '_'
	}, prefix)
	if max := uniqueMaxLen - 1 - len(suffix); len(p) > max {
		p = p[:max]
	}
	return p + "_" + suffix
}
