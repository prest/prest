package helpers

import (
	"regexp"
	"strings"
	"sync"
	"testing"
)

var uniqueRe = regexp.MustCompile(`^[a-z0-9_]+$`)

func TestUniqueNameFormat(t *testing.T) {
	t.Parallel()
	got := UniqueName(t, "crud_insert")
	if !regexp.MustCompile(`^crud_insert_[0-9a-f]{32}$`).MatchString(got) {
		t.Fatalf("unexpected format: %q", got)
	}
}

func TestUniqueNameLengthCap(t *testing.T) {
	t.Parallel()
	got := UniqueName(t, strings.Repeat("a", 100))
	if len(got) > 63 {
		t.Fatalf("len %d > 63: %q", len(got), got)
	}
	if !uniqueRe.MatchString(got) {
		t.Fatalf("bad chars: %q", got)
	}
}

func TestUniqueNameSanitizes(t *testing.T) {
	t.Parallel()
	got := UniqueName(t, "A-b.c")
	if !regexp.MustCompile(`^a_b_c_[0-9a-f]{32}$`).MatchString(got) {
		t.Fatalf("unexpected sanitization: %q", got)
	}
	if got := UniqueName(t, "é"); !uniqueRe.MatchString(got) {
		t.Fatalf("non-ascii not sanitized: %q", got)
	}
	if got := UniqueName(t, ""); !uniqueRe.MatchString(got) {
		t.Fatalf("empty prefix: %q", got)
	}
}

func TestUniqueNameConcurrentNoDuplicates(t *testing.T) {
	t.Parallel()
	const goroutines, perG = 8, 1250
	var (
		mu   sync.Mutex
		seen = make(map[string]struct{}, goroutines*perG)
		wg   sync.WaitGroup
	)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]string, 0, perG)
			for i := 0; i < perG; i++ {
				local = append(local, UniqueName(t, "dup"))
			}
			mu.Lock()
			defer mu.Unlock()
			for _, n := range local {
				if _, ok := seen[n]; ok {
					t.Errorf("duplicate name %q", n)
				}
				seen[n] = struct{}{}
			}
		}()
	}
	wg.Wait()
	if len(seen) != goroutines*perG {
		t.Fatalf("got %d unique names, want %d", len(seen), goroutines*perG)
	}
}
