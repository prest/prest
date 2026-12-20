package redisstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redismock/v9"
	"github.com/prest/prest/v2/cache"
)

func TestIncr(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "pre")
	// One MULTI/EXEC, no scripting: create with TTL if absent, INCR, PTTL.
	mock.ExpectTxPipeline()
	mock.ExpectSetNX("pre:k", 0, 5*time.Second).SetVal(true)
	mock.ExpectIncr("pre:k").SetVal(3)
	mock.ExpectPTTL("pre:k").SetVal(4200 * time.Millisecond)
	mock.ExpectTxPipelineExec()
	n, exp, err := s.Incr(context.Background(), "k", 5*time.Second)
	if err != nil || n != 3 || exp != 4200*time.Millisecond {
		t.Fatalf("got %d %v %v", n, exp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIncrRepairsKeyWithoutExpiry(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "")
	// A counter left without a TTL (PTTL -1) gets one, so it cannot deny forever.
	mock.ExpectTxPipeline()
	mock.ExpectSetNX("k", 0, time.Second).SetVal(false)
	mock.ExpectIncr("k").SetVal(40)
	mock.ExpectPTTL("k").SetVal(-1)
	mock.ExpectTxPipelineExec()
	mock.ExpectPExpire("k", time.Second).SetVal(true)
	n, exp, err := s.Incr(context.Background(), "k", time.Second)
	if err != nil || n != 40 || exp != time.Second {
		t.Fatalf("got %d %v %v", n, exp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIncrNoPrefixAndMissingKeyPTTL(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "")
	// PTTL -2 (key gone between INCR and PTTL) reports zero, never negative.
	mock.ExpectTxPipeline()
	mock.ExpectSetNX("k", 0, time.Second).SetVal(true)
	mock.ExpectIncr("k").SetVal(1)
	mock.ExpectPTTL("k").SetVal(-2)
	mock.ExpectTxPipelineExec()
	n, exp, err := s.Incr(context.Background(), "k", time.Second)
	if err != nil || n != 1 || exp != 0 {
		t.Fatalf("got %d %v %v", n, exp, err)
	}
}

func TestIncrErrors(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "")
	mock.ExpectTxPipeline()
	mock.ExpectSetNX("k", 0, time.Second).SetErr(errors.New("boom"))
	if _, _, err := s.Incr(context.Background(), "k", time.Second); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected the injected transaction error, got %v", err)
	}
	mock.ExpectTxPipeline()
	mock.ExpectSetNX("k", 0, time.Second).SetVal(false)
	mock.ExpectIncr("k").SetVal(2)
	mock.ExpectPTTL("k").SetVal(-1)
	mock.ExpectTxPipelineExec()
	mock.ExpectPExpire("k", time.Second).SetErr(errors.New("noperm"))
	if _, _, err := s.Incr(context.Background(), "k", time.Second); err == nil || !strings.Contains(err.Error(), "noperm") {
		t.Fatalf("expected the injected repair error, got %v", err)
	}
}

func TestExists(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "p")
	mock.ExpectExists("p:a").SetVal(1)
	mock.ExpectExists("p:b").SetVal(0)
	mock.ExpectExists("p:c").SetErr(errors.New("down"))
	if ok, err := s.Exists(context.Background(), "a"); !ok || err != nil {
		t.Fatal("a should exist")
	}
	if ok, err := s.Exists(context.Background(), "b"); ok || err != nil {
		t.Fatal("b should not exist")
	}
	if _, err := s.Exists(context.Background(), "c"); err == nil {
		t.Fatal("expected error")
	}
}

func TestSet(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "p")
	mock.ExpectSet("p:a", 1, 2*time.Second).SetVal("OK")
	mock.ExpectSet("p:b", 1, time.Second).SetErr(errors.New("down"))
	if err := s.Set(context.Background(), "a", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(context.Background(), "b", time.Second); err == nil {
		t.Fatal("expected error")
	}
}

func TestOpenSchemes(t *testing.T) {
	for _, u := range []string{"redis://localhost:6379/0", "rediss://localhost:6380/1"} {
		s, err := cache.Open(u, "p")
		if err != nil || s == nil {
			t.Fatalf("%s: %v", u, err)
		}
	}
}

func TestOpenInvalidURLDoesNotLeakSecret(t *testing.T) {
	_, err := cache.Open("redis://:s3cret@host:notaport/0", "")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks password: %v", err)
	}
}

// TestRejectsNonPositiveTTL verifies a zero or negative TTL is refused before
// any command reaches Redis: SET with no expiry would create a key that
// lives forever, and the memory backend refuses the same input.
func TestRejectsNonPositiveTTL(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "p")
	for _, ttl := range []time.Duration{0, -time.Second} {
		if _, _, err := s.Incr(context.Background(), "k", ttl); !errors.Is(err, cache.ErrInvalidTTL) {
			t.Fatalf("Incr ttl %v: got %v, want ErrInvalidTTL", ttl, err)
		}
		if err := s.Set(context.Background(), "k", ttl); !errors.Is(err, cache.ErrInvalidTTL) {
			t.Fatalf("Set ttl %v: got %v, want ErrInvalidTTL", ttl, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestIncrRepairOnVanishedKey verifies Incr reports no remaining time when
// the key disappeared between the transaction and the expiry repair:
// PEXPIRE answers false and nothing in Redis carries the requested TTL.
func TestIncrRepairOnVanishedKey(t *testing.T) {
	t.Parallel()
	db, mock := redismock.NewClientMock()
	s := New(db, "")
	mock.ExpectTxPipeline()
	mock.ExpectSetNX("k", 0, time.Second).SetVal(false)
	mock.ExpectIncr("k").SetVal(5)
	mock.ExpectPTTL("k").SetVal(-1)
	mock.ExpectTxPipelineExec()
	mock.ExpectPExpire("k", time.Second).SetVal(false)
	n, exp, err := s.Incr(context.Background(), "k", time.Second)
	if err != nil || n != 5 || exp != 0 {
		t.Fatalf("got %d %v %v, want 5 0 <nil>", n, exp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
