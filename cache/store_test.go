package cache

import (
	"context"
	"strings"
	"testing"
	"time"
)

type stubStore struct{ prefix string }

func (stubStore) Incr(context.Context, string, time.Duration) (int64, time.Duration, error) {
	return 0, 0, nil
}
func (stubStore) Exists(context.Context, string) (bool, error)     { return false, nil }
func (stubStore) Set(context.Context, string, time.Duration) error { return nil }

func TestRegisterAndOpen(t *testing.T) {
	Register("Stubtest", func(raw, prefix string) (Store, error) { return stubStore{prefix}, nil })
	// The registry is process-global: drop only this test's scheme so -count=N
	// does not trip the duplicate-registration panic.
	t.Cleanup(func() {
		openersMu.Lock()
		delete(openers, "stubtest")
		openersMu.Unlock()
	})
	s, err := Open("stubtest://host/1", "px")
	if err != nil {
		t.Fatal(err)
	}
	if s.(stubStore).prefix != "px" {
		t.Fatal("prefix not passed")
	}
}

func TestOpenErrors(t *testing.T) {
	if _, err := Open("nosuch://x", ""); err == nil || !strings.Contains(err.Error(), "nosuch") {
		t.Fatalf("err = %v", err)
	}
	if _, err := Open("not a url", ""); err == nil {
		t.Fatal("expected error")
	}
	if _, err := Open("://bad", ""); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestRegisterPanics(t *testing.T) {
	cases := map[string]func(){
		"empty":     func() { Register("", func(string, string) (Store, error) { return nil, nil }) },
		"nil":       func() { Register("niltest", nil) },
		"duplicate": func() { Register(MemoryScheme, func(string, string) (Store, error) { return nil, nil }) },
	}
	for name, f := range cases {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: expected panic", name)
				}
			}()
			f()
		}()
	}
}
