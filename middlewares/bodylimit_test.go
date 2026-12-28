package middlewares

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/batchvalues"
	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestbudget"
)

// countingReader counts the Read calls and bytes the layer pulls from the
// underlying request body.
type countingReader struct {
	r     io.Reader
	calls atomic.Int64
	bytes atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.calls.Add(1)
	n, err := c.r.Read(p)
	c.bytes.Add(int64(n))
	return n, err
}

// errAfterReader returns its data, then err on every later Read.
type errAfterReader struct {
	data []byte
	err  error
}

func (e *errAfterReader) Read(p []byte) (int, error) {
	if len(e.data) > 0 {
		n := copy(p, e.data)
		e.data = e.data[n:]
		return n, nil
	}
	return 0, e.err
}

// gatedReader blocks its first Read until gate closes, then fails like a
// client that went away; entered is signalled once the Read has started.
type gatedReader struct {
	gate    <-chan struct{}
	entered *sync.WaitGroup
	once    sync.Once
}

func (g *gatedReader) Read([]byte) (int, error) {
	g.once.Do(g.entered.Done)
	<-g.gate
	return 0, io.ErrUnexpectedEOF
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return b
}

// serveBL runs req through a negroni stack holding only bl, the way New
// mounts it, and records the response.
func serveBL(bl *bodyLimit, req *http.Request, next http.HandlerFunc) *httptest.ResponseRecorder {
	n := negroni.New(bl)
	n.UseHandlerFunc(next)
	rec := httptest.NewRecorder()
	n.ServeHTTP(rec, req)
	return rec
}

// chunkedRequest declares no length, like a chunked upload.
func chunkedRequest(body []byte) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/", &countingReader{r: bytes.NewReader(body)})
	req.ContentLength = -1
	return req
}

// assertBodyRefusal checks the exact bytes and headers of a layer refusal,
// including that the body is valid JSON (C8).
func assertBodyRefusal(t *testing.T, rec *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	require.Equal(t, status, rec.Code)
	assert.Equal(t, fmt.Sprintf("{\"error\":%q}\n", message), rec.Body.String())
	assert.Equal(t, "close", rec.Header().Get("Connection"))
	assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded))
	assert.Equal(t, message, decoded["error"])
	if status == http.StatusServiceUnavailable {
		assert.Equal(t, "1", rec.Header().Get("Retry-After"))
	} else {
		assert.Empty(t, rec.Header().Get("Retry-After"))
	}
}

func TestBodyLimitDefaults(t *testing.T) {
	t.Parallel()

	// Non-positive arguments fall back to the config defaults.
	bl := newBodyLimit(0, -1, 0)
	assert.Equal(t, config.DefaultHTTPMaxBodyBytes, bl.maxBody)
	assert.Equal(t, config.DefaultHTTPMaxInflightBodyBytes, bl.maxInflight)
	assert.Equal(t, time.Duration(config.DefaultHTTPReadTimeout)*time.Second, bl.stall)
	assert.Equal(t, time.Second, bl.wait)

	// The budget is never smaller than one body's fill: its bytes plus the
	// size-class rounding of its last segment and its segment list.
	bl = newBodyLimit(100, 10, time.Second)
	assert.Equal(t, int64(100)+fillOverhead(100), bl.maxInflight)
	assert.True(t, bl.sem.TryAcquire(100+fillOverhead(100)))
	assert.Less(t, fillOverhead(config.DefaultHTTPMaxBodyBytes), int64(32<<10), "the overhead stays small at the default")

	// The exported constructor returns the same layer.
	_, ok := BodyLimit(1, 1, time.Second).(*bodyLimit)
	assert.True(t, ok)
}

func TestBodyLimitReturns413(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		expect string
	}{
		{name: "declared length above the limit is refused unread"},
		{name: "expect 100-continue is refused before the client sends", expect: "100-continue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(16, 64, time.Second)
			src := &countingReader{r: strings.NewReader(strings.Repeat("a", 17))}
			req := httptest.NewRequest(http.MethodPost, "/", src)
			req.ContentLength = 17
			if tt.expect != "" {
				req.Header.Set("Expect", tt.expect)
			}
			called := false

			rec := serveBL(bl, req, func(http.ResponseWriter, *http.Request) { called = true })

			assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
			assert.False(t, called, "next must not run")
			assert.Zero(t, src.calls.Load(), "the body must not be read")
			assert.Zero(t, bl.inflight.Load())
		})
	}

	t.Run("a writer outside negroni is wrapped", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(16, 64, time.Second)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("a", 17)))
		rec := httptest.NewRecorder()

		bl.ServeHTTP(rec, req, func(http.ResponseWriter, *http.Request) { t.Error("next must not run") })

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
	})
}

func TestBodyLimitChunked(t *testing.T) {
	t.Parallel()

	const maxBody = 16
	over := bytes.Repeat([]byte("b"), maxBody+1)

	// A handler that answers its own error after a failed read, like Login.
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		t.Run(fmt.Sprintf("handler answer %d is replaced by 413", status), func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(maxBody, 64, time.Second)
			var readErr error

			rec := serveBL(bl, chunkedRequest(over), func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/csv")
				w.Header().Set("X-Handler", "1")
				_, readErr = io.ReadAll(r.Body)
				w.WriteHeader(status)
				_, _ = w.Write([]byte("handler output"))
			})

			assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
			assert.Empty(t, rec.Header().Get("X-Handler"))
			var mbe *http.MaxBytesError
			require.ErrorAs(t, readErr, &mbe)
			assert.Equal(t, int64(maxBody), mbe.Limit)
			assert.Zero(t, bl.inflight.Load())
		})
	}

	t.Run("handler that writes nothing still gets 413", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)

		rec := serveBL(bl, chunkedRequest(over), func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
		})

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
	})

	t.Run("http.Error after the read is replaced", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)

		rec := serveBL(bl, chunkedRequest(over), func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				http.Error(w, "bad", http.StatusBadRequest)
			}
		})

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
	})

	t.Run("flush after the read is replaced", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)

		rec := serveBL(bl, chunkedRequest(over), func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.(http.Flusher).Flush()
		})

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
	})

	t.Run("headers set before the layer survive the refusal", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)
		n := negroni.New(negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
			w.Header().Set("X-Request-Id", "rid-1")
			next(w, r)
		}), bl)
		n.UseHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Handler", "1")
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		})
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, chunkedRequest(over))

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
		assert.Equal(t, "rid-1", rec.Header().Get("X-Request-Id"))
		assert.Empty(t, rec.Header().Get("X-Handler"))
	})

	t.Run("exactly the limit reaches next byte for byte", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)
		body := randomBytes(t, maxBody)
		var got []byte

		rec := serveBL(bl, chunkedRequest(body), func(w http.ResponseWriter, r *http.Request) {
			var err error
			got, err = io.ReadAll(r.Body)
			assert.NoError(t, err)
			_, _ = w.Write([]byte("ok"))
		})

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "ok", rec.Body.String())
		assert.Equal(t, body, got)
		assert.Empty(t, rec.Header().Get("Connection"))
	})
}

func TestBodyLimitPassesBody(t *testing.T) {
	t.Parallel()

	t.Run("under the limit next reads identical bytes", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(10000, 20000, time.Second)
		body := randomBytes(t, 9000)
		var got []byte

		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), func(w http.ResponseWriter, r *http.Request) {
			var err error
			got, err = io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, segmentAlloc(int64(len(body))), bl.inflight.Load(), "the capacity charge is held while next runs")
			w.WriteHeader(http.StatusCreated)
		})

		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, body, got)
		assert.Zero(t, bl.inflight.Load(), "the charge is released when next returns")
	})

	t.Run("a downstream MaxBytesReader still applies", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 2048, time.Second)
		var readErr error

		serveBL(bl, chunkedRequest(bytes.Repeat([]byte("c"), 20)), func(w http.ResponseWriter, r *http.Request) {
			_, readErr = io.ReadAll(http.MaxBytesReader(w, r.Body, 10))
		})

		var mbe *http.MaxBytesError
		require.ErrorAs(t, readErr, &mbe)
		assert.Equal(t, int64(10), mbe.Limit)
	})

	t.Run("a request without a body gets no wrapper", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 2048, time.Second)

		rec := serveBL(bl, httptest.NewRequest(http.MethodGet, "/", nil), func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.NoBody, r.Body)
			_, wrapped := w.(*bodyLimitWriter)
			assert.False(t, wrapped)
		})

		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("a zero length body gets no wrapper", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 2048, time.Second)
		src := &countingReader{r: strings.NewReader("")}
		req := httptest.NewRequest(http.MethodPost, "/", src)
		req.ContentLength = 0

		serveBL(bl, req, func(w http.ResponseWriter, r *http.Request) {
			_, wrapped := w.(*bodyLimitWriter)
			assert.False(t, wrapped)
		})
	})

	t.Run("a body next never reads is never read", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 2048, time.Second)
		src := &countingReader{r: strings.NewReader(strings.Repeat("d", 100))}
		req := httptest.NewRequest(http.MethodPost, "/", src)
		req.ContentLength = 100

		rec := serveBL(bl, req, func(w http.ResponseWriter, r *http.Request) {
			assert.Zero(t, bl.inflight.Load())
			_, _ = w.Write([]byte("ignored body"))
			w.(http.Flusher).Flush()
		})

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Zero(t, src.calls.Load())
		assert.NoError(t, req.Body.Close())
	})
}

// parkTwo buffers two full bodies in parked handlers, so the budget of bl
// (two bodies) is full, and returns a release function per request.
func parkTwo(t *testing.T, bl *bodyLimit) []chan struct{} {
	t.Helper()
	buffered := make(chan struct{}, 2)
	releases := []chan struct{}{make(chan struct{}), make(chan struct{})}
	var wg sync.WaitGroup
	for _, release := range releases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("p"), int(bl.maxBody))))
			serveBL(bl, req, func(_ http.ResponseWriter, r *http.Request) {
				_, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				buffered <- struct{}{}
				<-release
			})
		}()
	}
	<-buffered
	<-buffered
	t.Cleanup(func() {
		for _, release := range releases {
			select {
			case <-release:
			default:
				close(release)
			}
		}
		wg.Wait()
	})
	require.Equal(t, 2*bl.maxBody, bl.inflight.Load())
	return releases
}

func TestBodyLimitInflightBudget(t *testing.T) {
	t.Parallel()

	const maxBody = 1024

	t.Run("a full budget answers 503 after the one second wait", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 2*maxBody, time.Second)
		parkTwo(t, bl)
		var readErr error

		start := time.Now()
		rec := serveBL(bl, chunkedRequest(bytes.Repeat([]byte("x"), maxBody)), func(w http.ResponseWriter, r *http.Request) {
			_, readErr = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		})
		elapsed := time.Since(start)

		assertBodyRefusal(t, rec, http.StatusServiceUnavailable, "server is busy, retry later")
		assert.Error(t, readErr)
		assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond)
		assert.Less(t, elapsed, 5*time.Second)
		assert.Equal(t, int64(2*maxBody), bl.inflight.Load(), "the refused request holds nothing")
	})

	t.Run("the request context bounds the wait", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 2*maxBody, time.Second)
		parkTwo(t, bl)
		ctx, cancel := context.WithCancel(context.Background())
		bl.onWait = cancel
		req := chunkedRequest(bytes.Repeat([]byte("x"), maxBody)).WithContext(ctx)

		start := time.Now()
		rec := serveBL(bl, req, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
		})

		assertBodyRefusal(t, rec, http.StatusServiceUnavailable, "server is busy, retry later")
		assert.Less(t, time.Since(start), 900*time.Millisecond)
	})

	t.Run("a parked request returning during the wait lets the third through", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 2*maxBody, time.Second)
		releases := parkTwo(t, bl)
		waiting := make(chan struct{})
		bl.onWait = func() { close(waiting) }
		body := randomBytes(t, maxBody)
		var got []byte
		done := make(chan *httptest.ResponseRecorder)

		go func() {
			done <- serveBL(bl, chunkedRequest(body), func(w http.ResponseWriter, r *http.Request) {
				var err error
				got, err = io.ReadAll(r.Body)
				assert.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			})
		}()
		<-waiting
		close(releases[0])
		rec := <-done

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, body, got)
	})

	t.Run("a panicking next still releases its charge", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 2*maxBody, time.Second)

		func() {
			defer func() { assert.Equal(t, "boom", recover()) }()
			serveBL(bl, chunkedRequest(bytes.Repeat([]byte("x"), maxBody)), func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				require.Equal(t, int64(maxBody), bl.inflight.Load())
				panic("boom")
			})
		}()

		assert.Zero(t, bl.inflight.Load())
		require.True(t, bl.sem.TryAcquire(2*maxBody), "the whole budget is free again")
		bl.sem.Release(2 * maxBody)
	})
}

func TestBodyLimitChargesOnlyReceived(t *testing.T) {
	t.Parallel()

	t.Run("idle declared bodies hold no budget", func(t *testing.T) {
		t.Parallel()
		const maxBody = 1024
		const idle = 4000
		bl := newBodyLimit(maxBody, maxBody, time.Second)
		gate := make(chan struct{})
		var entered, finished sync.WaitGroup
		entered.Add(idle)
		for range idle {
			finished.Add(1)
			go func() {
				defer finished.Done()
				req := httptest.NewRequest(http.MethodPost, "/", &gatedReader{gate: gate, entered: &entered})
				req.ContentLength = maxBody
				rec := serveBL(bl, req, func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
				})
				assert.Equal(t, http.StatusBadRequest, rec.Code)
			}()
		}
		entered.Wait()
		assert.Zero(t, bl.inflight.Load(), "requests that sent nothing are not charged")

		// A request that sends its whole body still gets the full budget.
		body := randomBytes(t, maxBody)
		var got []byte
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), func(w http.ResponseWriter, r *http.Request) {
			var err error
			got, err = io.ReadAll(r.Body)
			assert.NoError(t, err)
			w.WriteHeader(http.StatusOK)
		})
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, body, got)

		close(gate)
		finished.Wait()
		assert.Zero(t, bl.inflight.Load())
	})

	// The charge is the capacity held: nothing before the first byte, then
	// the segment the first byte opens (the declared 1024 bytes, under one
	// 64 KiB segment), which later bytes fill without a new charge.
	t.Run("the charge is the segment the first byte opens", func(t *testing.T) {
		t.Parallel()
		const k = 300
		bl := newBodyLimit(1024, 2048, time.Second)
		pr, pw := io.Pipe()
		req := httptest.NewRequest(http.MethodPost, "/", pr)
		req.ContentLength = 1024
		done := make(chan struct{})
		go func() {
			defer close(done)
			serveBL(bl, req, func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				assert.Equal(t, int64(1024), bl.inflight.Load())
			})
		}()

		require.Never(t, func() bool { return bl.inflight.Load() != 0 }, 20*time.Millisecond, time.Millisecond)
		_, err := pw.Write(bytes.Repeat([]byte("k"), k))
		require.NoError(t, err)
		require.Eventually(t, func() bool { return bl.inflight.Load() == 1024 }, 5*time.Second, time.Millisecond)
		_, err = pw.Write(bytes.Repeat([]byte("k"), k))
		require.NoError(t, err)
		require.NoError(t, pw.Close())
		<-done

		assert.Zero(t, bl.inflight.Load())
	})
}

func denseArray(values int) []byte {
	return []byte("[" + strings.TrimSuffix(strings.Repeat("1,", values), ",") + "]")
}

// decodeCharged decodes the request body through the charged decoder, the way
// the adapters do, and returns the decode error.
func decodeCharged(r *http.Request) error {
	_, err := batchvalues.DecodeValue(batchvalues.NewChargedDecoder(r.Body, nil),
		batchvalues.DecodeOptions{Charge: requestbudget.From(r.Context()).Charge})
	return err
}

// The memory built from a body is charged to the same in-flight budget as its
// bytes, through the request's charger: one request alone over the budget gets
// 413, a full budget gets 503 after the wait, nothing is charged after a
// refusal, and every charge is released when the request returns.
func TestBodyLimitChargesDecode(t *testing.T) {
	t.Parallel()

	t.Run("a decode larger than the whole budget gets 413 whatever the handler writes", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(2<<20, 4<<20, time.Second)
		body := denseArray(512 << 10)
		var decodeErr, afterErr error
		var inflightAfter int64
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), func(w http.ResponseWriter, r *http.Request) {
			decodeErr = decodeCharged(r)
			inflightAfter = bl.inflight.Load()
			afterErr = requestbudget.From(r.Context()).Charge(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body is too large to process")
		assert.ErrorIs(t, decodeErr, requestbudget.ErrExhausted)
		assert.ErrorIs(t, afterErr, requestbudget.ErrExhausted, "no charge after a refusal")
		assert.Zero(t, inflightAfter, "the refusal released the request's charge")
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("a full budget answers a decode-heavy request 503 after the wait", func(t *testing.T) {
		t.Parallel()
		const maxBody = 64 << 10
		bl := newBodyLimit(maxBody, 3*maxBody, time.Second)
		parkTwo(t, bl)
		body := denseArray(1000)
		var readErr, decodeErr error

		start := time.Now()
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			readErr = err
			r.Body = io.NopCloser(bytes.NewReader(raw))
			decodeErr = decodeCharged(r)
			w.WriteHeader(http.StatusOK)
		})
		elapsed := time.Since(start)

		require.NoError(t, readErr, "the body bytes fit the free budget")
		assertBodyRefusal(t, rec, http.StatusServiceUnavailable, "server is busy, retry later")
		assert.ErrorIs(t, decodeErr, requestbudget.ErrExhausted)
		assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond)
		assert.Less(t, elapsed, 5*time.Second)
		assert.Equal(t, int64(2*maxBody), bl.inflight.Load(), "the refused request holds nothing")
	})

	t.Run("a decode within the budget is charged and released", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<20, 8<<20, time.Second)
		body := denseArray(1000)
		var during int64
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, decodeCharged(r))
			require.NoError(t, requestbudget.From(r.Context()).Charge(0))
			during = bl.inflight.Load()
			w.WriteHeader(http.StatusOK)
		})

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, segmentAlloc(int64(len(body)))+int64(batchvalues.ValueCost+1000*(batchvalues.ValueCost+1)), during)
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("only requests with a body get a charger", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 2048, time.Second)
		var withBody, bodiless bool
		serveBL(bl, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}")), func(_ http.ResponseWriter, r *http.Request) {
			_, withBody = requestbudget.From(r.Context()).(*bodyState)
		})
		serveBL(bl, httptest.NewRequest(http.MethodGet, "/", nil), func(_ http.ResponseWriter, r *http.Request) {
			_, bodiless = requestbudget.From(r.Context()).(*bodyState)
		})
		assert.True(t, withBody)
		assert.False(t, bodiless)
	})
}

func TestBodyLimitReadErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{name: "deadline exceeded", err: os.ErrDeadlineExceeded, status: http.StatusRequestTimeout, message: "request body read timed out"},
		{name: "wrapped deadline as HTTP/2 does", err: fmt.Errorf("http2: stream body: %w", os.ErrDeadlineExceeded), status: http.StatusRequestTimeout, message: "request body read timed out"},
		{name: "net timeout", err: timeoutNetError{}, status: http.StatusRequestTimeout, message: "request body read timed out"},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, status: http.StatusBadRequest, message: "could not read request body"},
		{name: "connection reset", err: errors.New("connection reset by peer"), status: http.StatusBadRequest, message: "could not read request body"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(1024, 2048, time.Second)
			req := httptest.NewRequest(http.MethodPost, "/", &errAfterReader{data: []byte("partial"), err: tt.err})
			req.ContentLength = 100
			var firstErr, secondErr error
			var chargeAfterRead int64

			rec := serveBL(bl, req, func(w http.ResponseWriter, r *http.Request) {
				_, firstErr = io.ReadAll(r.Body)
				chargeAfterRead = bl.inflight.Load()
				_, secondErr = r.Body.Read(make([]byte, 8))
				_, _ = w.Write([]byte("ok"))
			})

			assertBodyRefusal(t, rec, tt.status, tt.message)
			assert.Equal(t, tt.err, firstErr)
			assert.Equal(t, tt.err, secondErr, "every later Read returns the same error")
			assert.Zero(t, chargeAfterRead, "a refusal releases the charge at once")
			assert.NotContains(t, rec.Body.String(), "partial")
		})
	}
}

// stallProto starts a live server over one protocol.
type stallProto struct {
	name  string
	major int
	start func(http.Handler) *httptest.Server
}

func stallProtos() []stallProto {
	return []stallProto{
		{name: "HTTP/1", major: 1, start: httptest.NewServer},
		{name: "HTTP/2", major: 2, start: func(h http.Handler) *httptest.Server {
			srv := httptest.NewUnstartedServer(h)
			srv.EnableHTTP2 = true
			srv.StartTLS()
			return srv
		}},
	}
}

func startStallServer(t *testing.T, p stallProto, bl *bodyLimit, h http.HandlerFunc) (*httptest.Server, *http.Client) {
	t.Helper()
	n := negroni.New(bl)
	n.UseHandlerFunc(h)
	srv := p.start(n)
	t.Cleanup(srv.Close)
	return srv, srv.Client()
}

func TestBodyLimitWriteStall(t *testing.T) {
	t.Parallel()

	const stall = 300 * time.Millisecond

	for _, p := range stallProtos() {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()

			t.Run("a reading client is not cut across a pause", func(t *testing.T) {
				t.Parallel()
				bl := newBodyLimit(4<<20, 16<<20, stall)
				first := randomBytes(t, 1<<10)
				big := randomBytes(t, 1<<20)
				srv, client := startStallServer(t, p, bl, func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil || len(body) != 1<<10 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_, _ = w.Write(first)
					w.(http.Flusher).Flush()
					time.Sleep(3 * stall)
					_, _ = w.Write(big)
				})

				resp, err := client.Post(srv.URL, "application/octet-stream", bytes.NewReader(randomBytes(t, 1<<10)))
				require.NoError(t, err)
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)

				require.NoError(t, err)
				assert.Equal(t, p.major, resp.ProtoMajor)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.True(t, bytes.Equal(append(first, big...), got), "response must arrive byte for byte")
			})

			t.Run("a non-reading client releases the charge after the stall", func(t *testing.T) {
				t.Parallel()
				bl := newBodyLimit(2<<20, 16<<20, stall)
				type result struct {
					elapsed time.Duration
					err     error
				}
				done := make(chan result, 1)
				srv, client := startStallServer(t, p, bl, func(w http.ResponseWriter, r *http.Request) {
					if _, err := io.ReadAll(r.Body); err != nil {
						done <- result{err: err}
						return
					}
					chunk := make([]byte, 32<<10)
					start := time.Now()
					var err error
					for total := 0; total < 64<<20 && err == nil; total += len(chunk) {
						_, err = w.Write(chunk)
					}
					done <- result{elapsed: time.Since(start), err: err}
				})

				resp, err := client.Post(srv.URL, "application/octet-stream", bytes.NewReader(randomBytes(t, 1<<20)))
				require.NoError(t, err)
				defer resp.Body.Close()
				assert.Equal(t, p.major, resp.ProtoMajor)

				select {
				case res := <-done:
					require.Error(t, res.err, "the stalled write must fail")
					assert.Less(t, res.elapsed, stall+time.Second)
				case <-time.After(15 * time.Second):
					t.Fatal("handler still blocked on a client that reads nothing")
				}
				require.Eventually(t, func() bool { return bl.inflight.Load() == 0 }, 5*time.Second, 5*time.Millisecond)
			})

			t.Run("a slow bodiless request after a charged one still gets its response", func(t *testing.T) {
				t.Parallel()
				bl := newBodyLimit(1<<20, 4<<20, stall)
				srv, client := startStallServer(t, p, bl, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = io.ReadAll(r.Body)
						_, _ = w.Write(bytes.Repeat([]byte("r"), 40<<10))
						return
					}
					time.Sleep(2 * stall)
					_, _ = w.Write([]byte("late"))
				})

				resp, err := client.Post(srv.URL, "application/octet-stream", strings.NewReader("charged"))
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())

				reused := false
				ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
				})
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
				require.NoError(t, err)
				resp, err = client.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				got, err := io.ReadAll(resp.Body)

				require.NoError(t, err)
				assert.True(t, reused, "the second request must reuse the connection")
				assert.Equal(t, "late", string(got))
			})

			t.Run("a bodiless request never arms a write deadline", func(t *testing.T) {
				t.Parallel()
				bl := newBodyLimit(1<<20, 4<<20, stall)
				var calls atomic.Int64
				bl.setDeadline = func(rc *http.ResponseController, d time.Time) error {
					calls.Add(1)
					return rc.SetWriteDeadline(d)
				}
				payload := randomBytes(t, 8<<20)
				srv, client := startStallServer(t, p, bl, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						_, _ = io.ReadAll(r.Body)
						_, _ = w.Write([]byte("charged"))
						return
					}
					_, _ = w.Write(payload)
				})

				// A slow reader pauses 3 x stall mid-response and still gets every byte.
				resp, err := client.Get(srv.URL)
				require.NoError(t, err)
				defer resp.Body.Close()
				head := make([]byte, 64<<10)
				_, err = io.ReadFull(resp.Body, head)
				require.NoError(t, err)
				time.Sleep(3 * stall)
				rest, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				assert.True(t, bytes.Equal(payload, append(head, rest...)))
				assert.Zero(t, calls.Load(), "no deadline for a bodiless request")

				// The hook does count: a charged request arms and clears it.
				resp2, err := client.Post(srv.URL, "text/plain", strings.NewReader("body"))
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp2.Body)
				require.NoError(t, resp2.Body.Close())
				assert.Positive(t, calls.Load())
			})
		})
	}
}

func TestBodyLimitWriterInterfaces(t *testing.T) {
	t.Parallel()

	t.Run("the wrapped writer keeps negroni, Flusher and deadlines", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 2048, time.Second)
		type checks struct {
			negroni, flusher, hijacker, readerFrom bool
			deadlineErr                            error
		}
		seen := make(chan checks, 1)
		srv, client := startStallServer(t, stallProtos()[0], bl, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			var c checks
			_, c.negroni = w.(negroni.ResponseWriter)
			_, c.flusher = w.(http.Flusher)
			_, c.hijacker = w.(http.Hijacker)
			_, c.readerFrom = w.(io.ReaderFrom)
			rc := http.NewResponseController(w)
			c.deadlineErr = rc.SetWriteDeadline(time.Now().Add(time.Minute))
			_ = rc.SetWriteDeadline(time.Time{})
			seen <- c
		})

		resp, err := client.Post(srv.URL, "text/plain", strings.NewReader("body"))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		c := <-seen

		assert.True(t, c.negroni)
		assert.True(t, c.flusher)
		assert.False(t, c.hijacker, "no other optional interfaces")
		assert.False(t, c.readerFrom, "no other optional interfaces")
		assert.NoError(t, c.deadlineErr)
	})

	t.Run("negroni's logger sees the replaced status", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(16, 64, time.Second)
		var logs bytes.Buffer
		logger := negroni.NewLogger()
		logger.ALogger = log.New(&logs, "", 0)
		logger.SetFormat("{{.Status}}")
		n := negroni.New(logger, bl)
		n.UseHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusBadRequest)
		})
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, chunkedRequest(bytes.Repeat([]byte("l"), 17)))

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.Equal(t, "413\n", logs.String())
	})

	t.Run("a refusal after headers were sent fails later writes", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(16, 64, time.Second)
		var writeErr, headerErr error
		var n int

		rec := serveBL(bl, chunkedRequest(bytes.Repeat([]byte("h"), 17)), func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, headerErr = w.Write([]byte("partial"))
			_, _ = io.ReadAll(r.Body)
			n, writeErr = w.Write([]byte("more"))
			w.(http.Flusher).Flush()
			w.WriteHeader(http.StatusTeapot)
			assert.Zero(t, bl.inflight.Load())
		})

		assert.NoError(t, headerErr)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "partial", rec.Body.String())
		var mbe *http.MaxBytesError
		assert.ErrorAs(t, writeErr, &mbe)
		assert.Zero(t, n)
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("reading the body from another goroutine while writing is safe", func(t *testing.T) {
		t.Parallel()
		for _, size := range []int{10, 17} {
			for range 20 {
				bl := newBodyLimit(16, 64, time.Second)
				rec := serveBL(bl, chunkedRequest(bytes.Repeat([]byte("g"), size)), func(w http.ResponseWriter, r *http.Request) {
					done := make(chan struct{})
					go func() {
						defer close(done)
						_, _ = io.ReadAll(r.Body)
					}()
					w.Header().Set("X-Async", "1")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("x"))
					<-done
				})
				if size <= 16 {
					assert.Equal(t, http.StatusOK, rec.Code)
				} else {
					assert.Contains(t, []int{http.StatusOK, http.StatusRequestEntityTooLarge}, rec.Code)
				}
				assert.Zero(t, bl.inflight.Load())
			}
		}
	})

	t.Run("a read after next returned is refused and charges nothing", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(16, 64, time.Second)
		var body io.ReadCloser

		serveBL(bl, chunkedRequest([]byte("late")), func(_ http.ResponseWriter, r *http.Request) {
			body = r.Body
		})
		_, err := io.ReadAll(body)

		assert.Error(t, err)
		assert.Zero(t, bl.inflight.Load())
		require.True(t, bl.sem.TryAcquire(64))
	})
}

// stackWith serves through baseStack with bl as its body layer, then h, the
// way New mounts it.
func stackWith(bl *bodyLimit, h http.HandlerFunc) *negroni.Negroni {
	n := negroni.New(baseStack(30, "", bl)...)
	n.UseHandlerFunc(h)
	return n
}

// sampleWriter stands for the server's writer: it sees every Write that
// reaches the connection.
type sampleWriter struct {
	http.ResponseWriter
	onWrite func(p []byte)
}

func (s *sampleWriter) Write(p []byte) (int, error) {
	if s.onWrite != nil {
		s.onWrite(p)
	}
	return s.ResponseWriter.Write(p)
}

func (s *sampleWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// smallBufListener shrinks the server's socket send buffer so a reader that
// stops is felt quickly.
type smallBufListener struct{ net.Listener }

func (l smallBufListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetWriteBuffer(64 << 10)
	}
	return c, err
}

// startLive serves h over HTTP/1 or HTTP/2 with small socket buffers and,
// for HTTP/2, a 64 KiB flow-control window, so kernel and window slack stay
// small next to the responses the tests send.
func startLive(t *testing.T, major int, h http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = smallBufListener{srv.Listener}
	if major == 2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	client := srv.Client()
	tr := client.Transport.(*http.Transport)
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetReadBuffer(64 << 10)
		}
		return c, err
	}
	tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerConnection: 64 << 10, MaxReceiveBufferPerStream: 64 << 10}
	return srv, client
}

// timedStack runs the stack and reports when its ServeHTTP returned.
func timedStack(n http.Handler, returned chan<- time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.ServeHTTP(w, r)
		returned <- time.Now()
	})
}

// writeChunks writes total bytes in 32 KiB chunks and returns the first error.
func writeChunks(w http.ResponseWriter, total int) error {
	chunk := make([]byte, 32<<10)
	for sent := 0; sent < total; sent += len(chunk) {
		if _, err := w.Write(chunk); err != nil {
			return err
		}
	}
	return nil
}

// The body layer wraps the response write of every body-carrying request on
// the real connection (S78, C19).
func TestBodyLimitWrapsResponseWrite(t *testing.T) {
	// Timing test: no top-level t.Parallel (plan v7 Behaviour 9); its
	// subtests still run in parallel with each other.
	for _, p := range stallProtos() {
		t.Run(p.name+": write deadlines are armed on the connection while HandlerSet's response is written", func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(1<<20, 16<<20, 10*time.Second)
			var writing atomic.Bool
			var armedWhileWriting, calls atomic.Int64
			var mu sync.Mutex
			var errs []error
			bl.setDeadline = func(rc *http.ResponseController, d time.Time) error {
				err := rc.SetWriteDeadline(d)
				calls.Add(1)
				if !d.IsZero() && writing.Load() {
					armedWhileWriting.Add(1)
				}
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return err
			}
			payload := bytes.Repeat([]byte("w"), 1<<20)
			srv, client := startLive(t, p.major, stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.ReadAll(r.Body); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				writing.Store(true)
				_, _ = w.Write(payload)
				writing.Store(false)
			}))

			resp, err := client.Post(srv.URL, "application/octet-stream", bytes.NewReader(randomBytes(t, 64<<10)))
			require.NoError(t, err)
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			assert.Equal(t, p.major, resp.ProtoMajor)
			assert.Equal(t, len(payload), len(got))
			assert.GreaterOrEqual(t, armedWhileWriting.Load(), int64(2), "a deadline is armed per piece of the real write")
			assert.GreaterOrEqual(t, calls.Load(), int64(2))
			mu.Lock()
			defer mu.Unlock()
			for _, e := range errs {
				assert.NoError(t, e, "the deadline reaches the connection, not a recorder")
			}
		})
	}

	t.Run("HTTP/1: a raw client that never reads a 64 MiB response is cut after the stall", func(t *testing.T) {
		t.Parallel()
		const stall = time.Second
		bl := newBodyLimit(1<<20, 16<<20, stall)
		returned := make(chan time.Time, 1)
		started := make(chan time.Time, 1)
		writeErr := make(chan error, 1)
		srv, _ := startLive(t, 1, timedStack(stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				writeErr <- err
				return
			}
			started <- time.Now()
			writeErr <- writeChunks(w, 64<<20)
		}), returned))

		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		_ = conn.(*net.TCPConn).SetReadBuffer(64 << 10)
		_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", 64<<10)
		require.NoError(t, err)
		_, err = conn.Write(randomBytes(t, 64<<10))
		require.NoError(t, err)

		var start time.Time
		select {
		case start = <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the handler never started writing")
		}
		select {
		case end := <-returned:
			assert.Less(t, end.Sub(start), stall+2*time.Second)
		case <-time.After(15 * time.Second):
			t.Fatal("the stack still blocks on a client that reads nothing")
		}
		assert.Error(t, <-writeErr, "the stalled write fails")
		require.Eventually(t, func() bool { return bl.inflight.Load() == 0 }, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("HTTP/2: a stream that is never read is reset after the stall", func(t *testing.T) {
		t.Parallel()
		const stall = time.Second
		bl := newBodyLimit(1<<20, 16<<20, stall)
		returned := make(chan time.Time, 1)
		started := make(chan time.Time, 1)
		writeErr := make(chan error, 1)
		srv, client := startLive(t, 2, timedStack(stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				writeErr <- err
				return
			}
			started <- time.Now()
			writeErr <- writeChunks(w, 64<<20)
		}), returned))

		resp, err := client.Post(srv.URL, "application/octet-stream", bytes.NewReader(randomBytes(t, 64<<10)))
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, 2, resp.ProtoMajor)

		var start time.Time
		select {
		case start = <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the handler never started writing")
		}
		select {
		case end := <-returned:
			assert.Less(t, end.Sub(start), stall+2*time.Second)
		case <-time.After(15 * time.Second):
			t.Fatal("the stack still blocks on a stream nobody reads")
		}
		assert.Error(t, <-writeErr, "the stalled write fails")
		_, err = io.Copy(io.Discard, resp.Body)
		assert.Error(t, err, "the stream was reset")
		require.Eventually(t, func() bool { return bl.inflight.Load() == 0 }, 2*time.Second, 5*time.Millisecond)
	})
}

// jsonArray returns a JSON array of zeros of about size bytes.
func jsonArray(size int) []byte {
	n := max((size-1)/2, 1)
	return append([]byte("["+strings.Repeat("0,", n-1)), "0]"...)
}

// The render step's memory is charged before SQL, held only until the
// output is rendered or passes through, and the body charge outlives the
// real write (S79, C20).
func TestBodyLimitChargesRender(t *testing.T) {
	// Timing test (the 503 within 1.5 s): no top-level t.Parallel.
	t.Run("(1) a JSON response is written while the body is still charged", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(2<<20, 16<<20, time.Second)
		payload := bytes.Repeat([]byte("j"), 1<<20)
		var samples []int64
		n := stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			_, _ = w.Write(payload)
		})
		rec := httptest.NewRecorder()
		sw := &sampleWriter{ResponseWriter: rec, onWrite: func([]byte) { samples = append(samples, bl.inflight.Load()) }}

		n.ServeHTTP(sw, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(randomBytes(t, 1<<20))))

		require.NotEmpty(t, samples)
		for _, s := range samples {
			assert.GreaterOrEqual(t, s, int64(1<<20))
		}
		assert.Equal(t, len(payload), rec.Body.Len())
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("(2) an xml request a 4 MiB budget cannot reserve for gets 413 and runs no SQL", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<20, 4<<20, time.Second)
		var sql atomic.Bool
		n := stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
				return
			}
			sql.Store(true)
		})
		rec := httptest.NewRecorder()

		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/?_renderer=xml", bytes.NewReader(randomBytes(t, 64<<10))))

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body is too large to process")
		assert.False(t, sql.Load(), "the handler's SQL never runs")
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("(3) the reserve is held after the body arrives, a busy budget answers 503 and a slow sender holds none", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<20, 16<<20, time.Second)
		const body = 64 << 10
		parked, release := make(chan struct{}), make(chan struct{})
		var sql atomic.Int64
		n := stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
				return
			}
			sql.Add(1)
			if r.URL.Query().Get("park") != "" {
				close(parked)
				<-release
			}
			_, _ = w.Write([]byte(`[]`))
		})

		first := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/?_renderer=xml&park=1", bytes.NewReader(randomBytes(t, body))))
			first <- rec
		}()
		<-parked
		held := bl.inflight.Load()
		assert.GreaterOrEqual(t, held, int64(renderReserve+body), "parked after its body: reserve + body")

		start := time.Now()
		rec := httptest.NewRecorder()
		n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/?_renderer=xml", bytes.NewReader(randomBytes(t, body))))
		assert.LessOrEqual(t, time.Since(start), 1500*time.Millisecond)
		assertBodyRefusal(t, rec, http.StatusServiceUnavailable, "server is busy, retry later")
		assert.Equal(t, int64(1), sql.Load(), "the second request's SQL never runs")
		assert.Equal(t, held, bl.inflight.Load())

		pr, pw := io.Pipe()
		slow := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/?_renderer=xml", pr)
			req.ContentLength = -1
			rec := httptest.NewRecorder()
			n.ServeHTTP(rec, req)
			slow <- rec
		}()
		_, err := pw.Write(make([]byte, 4<<10))
		require.NoError(t, err)
		// A chunked sender holds the one 64 KiB segment its first bytes opened.
		require.Eventually(t, func() bool { return bl.inflight.Load() == held+bodyLimitSegmentSize }, 2*time.Second, time.Millisecond)
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, held+bodyLimitSegmentSize, bl.inflight.Load(), "a sender parked mid-body holds only the segment it is filling")
		require.NoError(t, pw.CloseWithError(io.ErrUnexpectedEOF))
		assert.Equal(t, http.StatusBadRequest, (<-slow).Code)

		close(release)
		assert.Equal(t, http.StatusOK, (<-first).Code)
		assert.Equal(t, int64(1), sql.Load())
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("(4) a 40 KiB xml response passes through as JSON, uncopied, with the reserve released", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<20, 16<<20, time.Second)
		const body = 64 << 10
		payload := jsonArray(40 << 10)
		var samples []int64
		shared := true
		n := stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("X-Handler", "kept")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(payload)
		})
		rec := httptest.NewRecorder()
		sw := &sampleWriter{ResponseWriter: rec, onWrite: func(p []byte) {
			samples = append(samples, bl.inflight.Load())
			if len(p) > 0 && &p[0] != &payload[0] && &p[0] != &payload[bodyLimitWritePiece] {
				shared = false
			}
		}}

		n.ServeHTTP(sw, httptest.NewRequest(http.MethodPost, "/?_renderer=xml", bytes.NewReader(randomBytes(t, body))))

		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.Equal(t, "json", rec.Header().Get("Prest-Renderer-Fallback"))
		assert.Equal(t, "kept", rec.Header().Get("X-Handler"))
		assert.True(t, bytes.Equal(payload, rec.Body.Bytes()))
		assert.True(t, shared, "the server's writer gets the handler's own slice")
		require.NotEmpty(t, samples)
		for _, s := range samples {
			assert.Equal(t, int64(body), s, "the reserve is 0 once the response passes through")
		}
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("(5) an xml response under renderCap keeps only its output size of the reserve", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<20, 16<<20, time.Second)
		const body = 64 << 10
		payload := []byte(`[{"a":"` + strings.Repeat("x", renderCap/2) + `"}]`)
		type sample struct{ inflight, size int64 }
		var samples []sample
		n := stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			_, _ = w.Write(payload)
		})
		rec := httptest.NewRecorder()
		sw := &sampleWriter{ResponseWriter: rec, onWrite: func(p []byte) {
			samples = append(samples, sample{bl.inflight.Load(), int64(len(p))})
		}}

		n.ServeHTTP(sw, httptest.NewRequest(http.MethodPost, "/?_renderer=xml", bytes.NewReader(randomBytes(t, body))))

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/xml", rec.Header().Get("Content-Type"))
		assert.True(t, strings.HasPrefix(rec.Body.String(), "<objects>"))
		require.Len(t, samples, 1)
		assert.Equal(t, int64(body)+samples[0].size, samples[0].inflight, "body + rendered output, not 8 MiB")
		assert.Zero(t, bl.inflight.Load())
	})
}

// A Login-like handler that stops on a body error gets the body layer's
// recorded refusal and never queries (S80).
func TestBodyLimitLoginRefusal(t *testing.T) {
	t.Parallel()

	bl := newBodyLimit(64<<10, 64<<10, time.Second)
	bl.wait = 100 * time.Millisecond
	require.True(t, bl.sem.TryAcquire(64<<10), "other requests hold the whole budget")
	defer bl.sem.Release(64 << 10)
	var queried atomic.Bool
	n := stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
		var login struct{ Username, Password string }
		if err := json.NewDecoder(r.Body).Decode(&login); err != nil {
			http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
			return
		}
		queried.Store(true)
	})
	rec := httptest.NewRecorder()

	n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth", strings.NewReader(`{"username":"a","password":"b"}`)))

	assertBodyRefusal(t, rec, http.StatusServiceUnavailable, "server is busy, retry later")
	assert.False(t, queried.Load(), "no user-store query after a body refusal")
}

// The reserve never outlives a release, never rises after one, and does
// nothing once the request is refused or finished.
func TestBodyLimitReserveEdges(t *testing.T) {
	t.Parallel()

	reserverOf := func(t *testing.T, r *http.Request) requestbudget.Reserver {
		t.Helper()
		c, ok := requestbudget.Lookup(r.Context())
		require.True(t, ok)
		res, ok := c.(requestbudget.Reserver)
		require.True(t, ok, "the body layer's charger reserves")
		return res
	}

	t.Run("a reserve after the body arrived is charged at once and only shrinks", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<10, 1<<20, time.Second)
		var steps []int64
		serveBL(bl, chunkedRequest(bytes.Repeat([]byte("r"), 100)), func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			res := reserverOf(t, r)
			res.ReserveAfterBody(0)
			steps = append(steps, bl.inflight.Load())
			res.ReserveAfterBody(1000)
			steps = append(steps, bl.inflight.Load())
			res.ReleaseReserve(10)
			steps = append(steps, bl.inflight.Load())
			res.ReserveAfterBody(500)
			steps = append(steps, bl.inflight.Load())
			res.ReleaseReserve(100)
			steps = append(steps, bl.inflight.Load())
			res.ReleaseReserve(-5)
			steps = append(steps, bl.inflight.Load())
		})
		// The 100-byte chunked body holds one segment of the 1 KiB maximum.
		const seg = 1 << 10
		assert.Equal(t, []int64{seg, seg + 1000, seg + 10, seg + 10, seg + 10, seg}, steps)
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("a pending reserve shrunk before the body arrives charges only what is kept", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<10, 1<<20, time.Second)
		var after int64
		serveBL(bl, chunkedRequest(bytes.Repeat([]byte("p"), 100)), func(_ http.ResponseWriter, r *http.Request) {
			res := reserverOf(t, r)
			res.ReserveAfterBody(1000)
			res.ReleaseReserve(7)
			_, _ = io.ReadAll(r.Body)
			after = bl.inflight.Load()
		})
		assert.Equal(t, int64(1<<10+7), after, "the body's segment plus the kept reserve")
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("a reserve the budget cannot hold after the body arrived refuses the request", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<10, 4<<10, time.Second)
		rec := serveBL(bl, chunkedRequest(bytes.Repeat([]byte("b"), 100)), func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			reserverOf(t, r).ReserveAfterBody(8 << 10)
			_, _ = w.Write([]byte("ignored"))
		})
		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body is too large to process")
		assert.Zero(t, bl.inflight.Load())
	})

	t.Run("after a refusal or after the handler returned, reserve calls do nothing", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(16, 1<<10, time.Second)
		var res requestbudget.Reserver
		serveBL(bl, chunkedRequest(bytes.Repeat([]byte("x"), 17)), func(_ http.ResponseWriter, r *http.Request) {
			res = reserverOf(t, r)
			_, _ = io.ReadAll(r.Body)
			res.ReserveAfterBody(100)
			res.ReleaseReserve(0)
			assert.Zero(t, bl.inflight.Load())
		})
		res.ReserveAfterBody(100)
		res.ReleaseReserve(0)
		assert.Zero(t, bl.inflight.Load())

		serveBL(bl, chunkedRequest([]byte("ok")), func(_ http.ResponseWriter, r *http.Request) {
			res = reserverOf(t, r)
			_, _ = io.ReadAll(r.Body)
		})
		res.ReserveAfterBody(100)
		res.ReleaseReserve(0)
		assert.Zero(t, bl.inflight.Load())
		st := res.(*bodyState)
		st.addReserved(5)
		assert.Zero(t, st.reserved, "a finished request takes no reserve")
	})
}

// A write whose rate budget is already spent fails at once without writing,
// tears the connection down with a past deadline, and every later Write and
// Flush fails the same way.
func TestBodyLimitRateFailsAtOnce(t *testing.T) {
	// Timing test: no t.Parallel.
	const stall = 50 * time.Millisecond
	bl := newBodyLimit(1<<30, 1<<30, stall)
	var mu sync.Mutex
	var deadlines []time.Time
	bl.setDeadline = func(_ *http.ResponseController, d time.Time) error {
		mu.Lock()
		deadlines = append(deadlines, d)
		mu.Unlock()
		return nil
	}
	var first, second, third error
	var n int
	rec := httptest.NewRecorder()
	slow := &sampleWriter{ResponseWriter: rec, onWrite: func([]byte) { time.Sleep(2 * stall) }}
	stack := negroni.New(bl)
	stack.UseHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_, first = w.Write(make([]byte, bodyLimitWritePiece))
		n, second = w.Write(make([]byte, bodyLimitWritePiece))
		_, third = w.Write([]byte("x"))
		w.(http.Flusher).Flush()
	})

	stack.ServeHTTP(slow, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body")))

	require.NoError(t, first, "the first piece has the free stall")
	assert.ErrorIs(t, second, os.ErrDeadlineExceeded)
	assert.Zero(t, n, "nothing is written once the budget is spent")
	assert.ErrorIs(t, third, os.ErrDeadlineExceeded)
	assert.Equal(t, bodyLimitWritePiece, rec.Body.Len())
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, deadlines)
	last := deadlines[len(deadlines)-1]
	assert.False(t, last.IsZero(), "the teardown deadline is not cleared")
	assert.True(t, last.Before(time.Now()), "the teardown deadline is in the past")
	assert.Zero(t, bl.inflight.Load())
}

// pacedRead reads body at about rate bytes per second until it ends or fails.
func pacedRead(body io.Reader, rate float64) (int64, error) {
	buf := make([]byte, 16<<10)
	start := time.Now()
	var total int64
	for {
		n, err := body.Read(buf)
		total += int64(n)
		if err != nil {
			return total, err
		}
		time.Sleep(time.Until(start.Add(time.Duration(float64(total) / rate * float64(time.Second)))))
	}
}

// A charged response must drain at no less than maxBody / stall, counted
// over the time the server is blocked writing (r6 B1, C23). Scaled from the
// plan's 1 MiB / 1 s / 12 MiB to 2 MiB / 500 ms / 8 MiB so the package stays
// inside make test-unit's 30 s; the 1.25x and 0.75x ratios are kept.
func TestBodyLimitMinResponseRate(t *testing.T) {
	// Timing test: no top-level t.Parallel; its subtests still run in
	// parallel with each other.
	const (
		maxBody  = 2 << 20
		stall    = 500 * time.Millisecond
		minRate  = float64(maxBody) / 0.5
		respSize = 8 << 20
		body     = 64 << 10
	)

	type outcome struct {
		first time.Time
		err   error
	}
	for _, major := range []int{1, 2} {
		t.Run(fmt.Sprintf("HTTP/%d", major), func(t *testing.T) {
			t.Parallel()

			serve := func(t *testing.T, h http.HandlerFunc) (*bodyLimit, *httptest.Server, *http.Client) {
				bl := newBodyLimit(maxBody, 64<<20, stall)
				srv, client := startLive(t, major, stackWith(bl, h))
				return bl, srv, client
			}
			post := func(t *testing.T, client *http.Client, url string) *http.Response {
				resp, err := client.Post(url, "application/octet-stream", bytes.NewReader(randomBytes(t, body)))
				require.NoError(t, err)
				require.Equal(t, major, resp.ProtoMajor)
				t.Cleanup(func() { _ = resp.Body.Close() })
				return resp
			}
			writer := func(size int, done chan<- outcome) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if _, err := io.ReadAll(r.Body); err != nil {
						done <- outcome{err: err}
						return
					}
					o := outcome{first: time.Now()}
					o.err = writeChunks(w, size)
					done <- o
				}
			}

			t.Run("(a) a reader at 1.25x the minimum rate gets the whole response", func(t *testing.T) {
				t.Parallel()
				done := make(chan outcome, 1)
				bl, srv, client := serve(t, writer(respSize, done))
				resp := post(t, client, srv.URL)

				n, err := pacedRead(resp.Body, 1.25*minRate)

				assert.ErrorIs(t, err, io.EOF)
				assert.Equal(t, int64(respSize), n)
				assert.NoError(t, (<-done).err, "every write succeeds")
				require.Eventually(t, func() bool { return bl.inflight.Load() == 0 }, 2*time.Second, 5*time.Millisecond)
			})

			t.Run("(b) a reader at 0.75x the minimum rate loses the connection", func(t *testing.T) {
				t.Parallel()
				done := make(chan outcome, 1)
				bl, srv, client := serve(t, writer(respSize, done))
				resp := post(t, client, srv.URL)

				n, err := pacedRead(resp.Body, 0.75*minRate)

				assert.Error(t, err)
				assert.NotErrorIs(t, err, io.EOF)
				assert.Less(t, n, int64(respSize))
				o := <-done
				assert.Error(t, o.err)
				assert.Less(t, time.Since(o.first), stall+time.Duration(float64(respSize)/minRate*float64(time.Second))+2*time.Second)
				require.Eventually(t, func() bool { return bl.inflight.Load() == 0 }, 2*time.Second, 5*time.Millisecond)
			})

			t.Run("(c) a reader that drains a piece just inside the stall each time is cut", func(t *testing.T) {
				t.Parallel()
				done := make(chan outcome, 1)
				bl, srv, client := serve(t, writer(4<<20, done))
				resp := post(t, client, srv.URL)
				go func() {
					buf := make([]byte, 64<<10)
					for {
						if _, err := io.ReadFull(resp.Body, buf); err != nil {
							return
						}
						time.Sleep(stall * 9 / 10)
					}
				}()

				select {
				case o := <-done:
					assert.Error(t, o.err)
					assert.Less(t, time.Since(o.first), 3*stall+2*time.Second)
				case <-time.After(3*stall + 4*time.Second):
					t.Fatal("a reader trickling inside the per-piece stall still holds the response")
				}
				require.Eventually(t, func() bool { return bl.inflight.Load() == 0 }, 2*time.Second, 5*time.Millisecond)
			})

			t.Run("(d) handler pauses cost a full-speed reader nothing", func(t *testing.T) {
				t.Parallel()
				done := make(chan outcome, 1)
				bl, srv, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					var err error
					for i := 0; i < 3 && err == nil; i++ {
						if i > 0 {
							time.Sleep(3 * stall)
						}
						err = writeChunks(w, 1<<20)
					}
					done <- outcome{err: err}
				})
				resp := post(t, client, srv.URL)

				got, err := io.ReadAll(resp.Body)

				require.NoError(t, err)
				assert.Len(t, got, 3<<20)
				assert.NoError(t, (<-done).err)
				require.Eventually(t, func() bool { return bl.inflight.Load() == 0 }, 2*time.Second, 5*time.Millisecond)
			})

			t.Run("(e) a pass-through xml response holds no reserve once it switches", func(t *testing.T) {
				t.Parallel()
				var beforeSwitch, afterSwitch atomic.Int64
				var bl *bodyLimit
				bl, srv, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					beforeSwitch.Store(bl.inflight.Load())
					_, _ = w.Write(jsonArray(40 << 10))
					afterSwitch.Store(bl.inflight.Load())
					_ = writeChunks(w, 1<<20)
				})
				resp := post(t, client, srv.URL+"/?_renderer=xml")

				_, err := io.Copy(io.Discard, resp.Body)

				require.NoError(t, err)
				assert.Equal(t, "json", resp.Header.Get("Prest-Renderer-Fallback"))
				assert.Equal(t, int64(body+renderReserve), beforeSwitch.Load())
				assert.Equal(t, int64(body), afterSwitch.Load(), "mid-write, only the body is held")
			})

			t.Run("(f) a bodiless response has no rate bound", func(t *testing.T) {
				t.Parallel()
				_, srv, client := serve(t, func(w http.ResponseWriter, _ *http.Request) {
					_ = writeChunks(w, 4<<20)
				})
				resp, err := client.Get(srv.URL)
				require.NoError(t, err)
				defer resp.Body.Close()

				n, err := pacedRead(resp.Body, 0.5*minRate)

				assert.ErrorIs(t, err, io.EOF)
				assert.Equal(t, int64(4<<20), n)
			})
		})
	}
}

// Edge cases of the body layer: a Content-Length that lies, HEAD requests,
// and _renderer values the render reserve must read the same way the
// renderer does.
func TestBodyLimitEdgeCases(t *testing.T) {
	t.Parallel()

	const maxBody = 16

	// A declared length under the cap does not admit a longer body: the cap
	// is decided on the bytes actually read.
	t.Run("a Content-Length under the cap with a longer body gets 413", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("l"), maxBody+1)))
		req.ContentLength = 8
		var readErr error

		rec := serveBL(bl, req, func(_ http.ResponseWriter, r *http.Request) {
			_, readErr = io.ReadAll(r.Body)
		})

		assert.Error(t, readErr, "the handler's read stops on the cap")
		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
		assert.Zero(t, bl.inflight.Load())
	})

	// A declared length above the real body is charged the one segment the
	// declared length opened (here 12 bytes, in a 16-byte size class), never
	// more than one segment.
	t.Run("a Content-Length above a short body charges only the segment it opened", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("abcd"))
		req.ContentLength = 12
		var got []byte
		var charged int64

		rec := serveBL(bl, req, func(w http.ResponseWriter, r *http.Request) {
			got, _ = io.ReadAll(r.Body)
			charged = bl.inflight.Load()
			w.WriteHeader(http.StatusNoContent)
		})

		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, "abcd", string(got))
		assert.Equal(t, segmentAlloc(12), charged)
		assert.Equal(t, int64(16), charged)
		assert.Zero(t, bl.inflight.Load())
	})

	// HEAD carries no body as a rule; one without a body is passed on
	// untouched and charged nothing.
	t.Run("a HEAD request without a body is passed on uncharged", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)
		var body io.ReadCloser

		rec := serveBL(bl, httptest.NewRequest(http.MethodHead, "/", nil), func(w http.ResponseWriter, r *http.Request) {
			body = r.Body
			w.WriteHeader(http.StatusOK)
		})

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, http.NoBody, body)
		assert.Zero(t, bl.inflight.Load())
	})

	// The method does not exempt a body from the cap.
	t.Run("a HEAD request with an oversize chunked body gets 413", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(maxBody, 64, time.Second)
		req := chunkedRequest(bytes.Repeat([]byte("h"), maxBody+1))
		req.Method = http.MethodHead

		rec := serveBL(bl, req, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
		})

		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 16 bytes")
		assert.Zero(t, bl.inflight.Load())
	})

	// The reserve and the renderer read the same first, case-sensitive
	// _renderer value: under a 4 MiB budget, which cannot hold the 8 MiB
	// reserve, a value the renderer serves as JSON runs, and one it serves
	// as XML is refused before the handler's SQL.
	renderers := []struct {
		query  string
		status int
	}{
		{query: "_renderer=XML", status: http.StatusOK},
		{query: "_renderer=json&_renderer=xml", status: http.StatusOK},
		{query: "_renderer=xml&_renderer=json", status: http.StatusRequestEntityTooLarge},
	}
	for _, tc := range renderers {
		t.Run("?"+tc.query+" answers "+http.StatusText(tc.status), func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(1<<20, 4<<20, time.Second)
			var sql atomic.Bool
			n := stackWith(bl, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.ReadAll(r.Body); err != nil {
					http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
					return
				}
				sql.Store(true)
				_, _ = w.Write([]byte(`[{"a":1}]`))
			})
			rec := httptest.NewRecorder()

			n.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/?"+tc.query, strings.NewReader(`{"a":1}`)))

			if tc.status == http.StatusOK {
				assert.Equal(t, http.StatusOK, rec.Code)
				assert.True(t, sql.Load(), "the handler runs")
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				assert.Equal(t, `[{"a":1}]`, rec.Body.String())
			} else {
				assertBodyRefusal(t, rec, tc.status, "request body is too large to process")
				assert.False(t, sql.Load(), "the handler's SQL never runs")
			}
			assert.Zero(t, bl.inflight.Load())
		})
	}
}

// fillSizes returns 2^k-1, 2^k+1 and 2^k + 4 KiB for the default exponents
// (they fit the package's 30 s under -race); PREST_CHARGE_SWEEP=1 sweeps
// every k from 10 to 23.
func fillSizes() []int {
	ks := []int{12, 17, 22}
	if os.Getenv("PREST_CHARGE_SWEEP") == "1" {
		ks = ks[:0]
		for k := 10; k <= 23; k++ {
			ks = append(ks, k)
		}
	}
	var sizes []int
	for _, k := range ks {
		sizes = append(sizes, 1<<k-1, 1<<k+1, 1<<k+4<<10)
	}
	return sizes
}

// fillAllocs returns the bytes fn allocated. The collector is off for the
// caller's test, so the delta is everything fn made.
func fillAllocs(fn func()) int64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc)
}

// TestBodyLimitCapacityCharged (C1, AC-11): for every size and both transfer
// forms, what fill allocates (measured from a fresh state, collector off) is
// at most what it has charged when it ends, and that charge is the capacity
// it holds: at least the body, at most the body plus one 64 KiB segment and
// the segment list (fill keeps no scratch buffer: it probes one byte before
// it makes a segment). Not parallel: MemStats is process-wide.
func TestBodyLimitCapacityCharged(t *testing.T) {
	old := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(old) })
	// point fills one fresh body and returns what the fill allocated and what
	// it had charged when it ended.
	point := func(form string, size int) (alloc, charge int64) {
		runtime.GC()
		body := bytes.Repeat([]byte{'b'}, size)
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		if form == "chunked" {
			req = chunkedRequest(body)
		}
		bl := newBodyLimit(10<<20, 100<<20, time.Minute)
		var got []byte
		rec := serveBL(bl, req, func(w http.ResponseWriter, r *http.Request) {
			first := make([]byte, 1)
			alloc = fillAllocs(func() { _, _ = r.Body.Read(first) })
			charge = bl.inflight.Load()
			rest, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			got = append(first, rest...)
			w.WriteHeader(http.StatusOK)
		})
		require.Equal(t, http.StatusOK, rec.Code)
		require.True(t, bytes.Equal(body, got), "%s %d: body passed byte-exact", form, size)
		require.Zero(t, bl.inflight.Load())
		return alloc, charge
	}
	for _, form := range []string{"content-length", "chunked"} {
		for _, size := range fillSizes() {
			// The least of three fresh runs: background goroutines of other
			// tests can only add to a process-wide TotalAlloc.
			alloc, charge := point(form, size)
			for range 2 {
				a, c := point(form, size)
				require.Equal(t, charge, c, "the charge is deterministic")
				alloc = min(alloc, a)
			}
			require.LessOrEqual(t, alloc, charge, "%s %d: fill allocated %d, charged %d", form, size, alloc, charge)
			require.GreaterOrEqual(t, charge, int64(size), "%s %d", form, size)
			require.LessOrEqual(t, charge, int64(size)+bodyLimitSegmentSize+fillOverhead(int64(size)), "%s %d: slack under one segment plus the segment list", form, size)
		}
	}
}

// TestBodyLimitCapacityRefused (C2, AC-11): a 4 MiB + 4 KiB chunked body is
// refused before the handler sees a byte when the budget left is below its
// capacity charge (though above its length), and passes when the budget left
// is at least that charge.
func TestBodyLimitCapacityRefused(t *testing.T) {
	t.Parallel()
	const size = 4<<20 + 4<<10
	const budget = 8 << 20
	body := bytes.Repeat([]byte{'c'}, size)

	capacity := func() int64 {
		bl := newBodyLimit(budget, budget, time.Minute)
		var charge int64
		serveBL(bl, chunkedRequest(body), func(_ http.ResponseWriter, r *http.Request) {
			_, _ = r.Body.Read(make([]byte, 1))
			charge = bl.inflight.Load()
		})
		return charge
	}()
	require.Greater(t, capacity, int64(size)+1024, "the capacity charge is above the length")

	for _, tc := range []struct {
		name   string
		left   int64
		status int
	}{
		{"budget left between the length and the capacity", int64(size) + 1024, http.StatusServiceUnavailable},
		{"budget left equal to the capacity", capacity, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(budget, budget, time.Minute)
			bl.wait = 20 * time.Millisecond
			// Another request holds the rest of the budget.
			require.True(t, bl.sem.TryAcquire(budget-tc.left))
			var readErr error
			var read int
			rec := serveBL(bl, chunkedRequest(body), func(w http.ResponseWriter, r *http.Request) {
				var got []byte
				got, readErr = io.ReadAll(r.Body)
				read = len(got)
				if readErr == nil {
					w.WriteHeader(http.StatusOK)
				}
			})
			if tc.status == http.StatusOK {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, size, read)
				require.NoError(t, readErr)
			} else {
				assertBodyRefusal(t, rec, tc.status, "server is busy, retry later")
				require.Error(t, readErr)
				require.Zero(t, read, "the handler never sees a byte")
			}
			bl.sem.Release(budget - tc.left)
			require.Zero(t, bl.inflight.Load())
		})
	}
}

// The body reports its unread length, filling it on first use, so readers
// such as ReadAllCharged can charge the exact copy before they make it.
func TestBodyLimitLen(t *testing.T) {
	t.Parallel()
	body := randomBytes(t, 200<<10)
	bl := newBodyLimit(1<<20, 4<<20, time.Minute)
	rec := serveBL(bl, chunkedRequest(body), func(w http.ResponseWriter, r *http.Request) {
		lr, ok := r.Body.(interface{ Len() int })
		require.True(t, ok)
		assert.Equal(t, len(body), lr.Len())
		head := make([]byte, 70<<10)
		n, err := io.ReadFull(r.Body, head)
		assert.NoError(t, err)
		assert.Equal(t, len(body)-n, lr.Len())
		got, err := batchvalues.ReadAllCharged(r.Body, requestbudget.From(r.Context()).Charge, nil)
		assert.NoError(t, err)
		assert.Equal(t, body[n:], got)
		assert.Equal(t, 0, lr.Len())
		w.WriteHeader(http.StatusOK)
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// A refused fill reports no bytes, and the read that follows fails.
	bl = newBodyLimit(1024, 1024, time.Minute)
	rec = serveBL(bl, chunkedRequest(make([]byte, 2048)), func(_ http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 0, r.Body.(interface{ Len() int }).Len())
		_, err := batchvalues.ReadAllCharged(r.Body, requestbudget.From(r.Context()).Charge, nil)
		assert.Error(t, err)
	})
	assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body exceeds the limit of 1024 bytes")
	require.Zero(t, bl.inflight.Load())
}

// transientOf returns the request's charger as a Transient.
func transientOf(t *testing.T, r *http.Request) requestbudget.Transient {
	t.Helper()
	c, ok := requestbudget.Lookup(r.Context())
	require.True(t, ok)
	tr, ok := c.(requestbudget.Transient)
	require.True(t, ok, "the body state keeps a transient mark")
	return tr
}

// TestBodyLimitChargeTransient (C6, AC-11, AC-12): the transient mark charges
// only its increases, refuses past the per-request maximum with 413 and past
// the shared budget with 503, and is released with the rest at finish.
//
// Invariant the mark relies on: transient holders (a decoder's read buffer,
// a driver's send buffer, fill's scratch) never live at the same time in one
// request; each dies before the next is made. The mark therefore pays for the
// largest one, not their sum. A change that keeps a decoder alive across a
// driver call breaks this and must charge the holders cumulatively instead.
func TestBodyLimitChargeTransient(t *testing.T) {
	t.Parallel()

	t.Run("increases only, released at finish", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<20, 4<<20, time.Minute)
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`)), func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			tr := transientOf(t, r)
			base := bl.inflight.Load()
			assert.NoError(t, tr.ChargeTransient(1000))
			assert.Equal(t, base+1000, bl.inflight.Load())
			assert.NoError(t, tr.ChargeTransient(400))
			assert.Equal(t, base+1000, bl.inflight.Load(), "a lower mark charges nothing")
			assert.NoError(t, tr.ChargeTransient(3000))
			assert.Equal(t, base+3000, bl.inflight.Load(), "only the increase is charged")
			assert.NoError(t, tr.ChargeTransient(0))
			assert.NoError(t, requestbudget.ChargeTransient(requestbudget.From(r.Context()), 3000))
			assert.Equal(t, base+3000, bl.inflight.Load())
			w.WriteHeader(http.StatusOK)
		})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Zero(t, bl.inflight.Load(), "the mark is released at finish")
	})

	t.Run("past the per-request maximum is 413", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 64<<10, time.Minute)
		var err error
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`)), func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			tr := transientOf(t, r)
			assert.NoError(t, tr.ChargeTransient(32<<10))
			err = tr.ChargeTransient(64<<10 + 1)
			assert.ErrorIs(t, tr.ChargeTransient(16), requestbudget.ErrExhausted, "a refused request accepts no more")
		})
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body is too large to process")
		require.Zero(t, bl.inflight.Load())
	})

	t.Run("past the shared budget is 503", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 64<<10, time.Minute)
		bl.wait = 10 * time.Millisecond
		var err error
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`)), func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			left := 64<<10 - bl.inflight.Load()
			require.True(t, bl.sem.TryAcquire(left-100))
			defer bl.sem.Release(left - 100)
			err = transientOf(t, r).ChargeTransient(200)
		})
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
		assertBodyRefusal(t, rec, http.StatusServiceUnavailable, "server is busy, retry later")
		require.Zero(t, bl.inflight.Load())
	})

	t.Run("concurrent requests release every byte", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(64<<10, 8<<20, time.Minute)
		var wg sync.WaitGroup
		for i := range 64 {
			wg.Go(func() {
				body := bytes.Repeat([]byte("x"), 1+i*997)
				serveBL(bl, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)), func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					tr := transientOf(t, r)
					var inner sync.WaitGroup
					for j := range 4 {
						inner.Go(func() { _ = tr.ChargeTransient(int64(j+1) * 1000) })
					}
					inner.Wait()
					_ = requestbudget.From(r.Context()).Charge(int64(i))
					w.WriteHeader(http.StatusOK)
				})
			})
		}
		wg.Wait()
		require.Zero(t, bl.inflight.Load())
	})
}

func stackOf(t *testing.T, r *http.Request) requestbudget.Stack {
	t.Helper()
	c, ok := requestbudget.Lookup(r.Context())
	require.True(t, ok)
	s, ok := c.(requestbudget.Stack)
	require.True(t, ok, "the body state keeps a stack mark")
	return s
}

// reusedConn reports whether the client's request ran on a reused connection.
func reusedConn(req *http.Request, reused *atomic.Bool) *http.Request {
	return req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	}))
}

// TestBodyLimitStackMark (S113, C5, AC-15): the stack mark charges only its
// increases, on top of the transient mark (both are held at once), refuses past
// the per-request maximum with 413 and past the shared budget with 503, and is
// released with the rest at finish. On HTTP/1 a request that charged a stack
// mark answers with Connection: close, so net/http ends the connection
// goroutine and frees the grown stack; a request that did not keeps alive. On
// HTTP/2 no answer carries Connection: close, because Go turns it into a GOAWAY
// for the whole connection. Time budget: 0.5 s.
func TestBodyLimitStackMark(t *testing.T) {
	t.Parallel()

	t.Run("increases only, on top of the transient mark, released at finish", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1<<20, 4<<20, time.Minute)
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`)), func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			s := stackOf(t, r)
			base := bl.inflight.Load()
			assert.NoError(t, transientOf(t, r).ChargeTransient(1000))
			assert.NoError(t, s.ChargeStack(2000))
			assert.Equal(t, base+3000, bl.inflight.Load(), "the stack mark adds to the transient mark")
			assert.NoError(t, s.ChargeStack(500))
			assert.Equal(t, base+3000, bl.inflight.Load(), "a lower mark charges nothing")
			assert.NoError(t, s.ChargeStack(5000))
			assert.Equal(t, base+6000, bl.inflight.Load(), "only the increase is charged")
			assert.NoError(t, transientOf(t, r).ChargeTransient(1000))
			assert.NoError(t, requestbudget.ChargeStack(requestbudget.From(r.Context()), 5000))
			assert.NoError(t, s.ChargeStack(0))
			assert.Equal(t, base+6000, bl.inflight.Load())
			w.WriteHeader(http.StatusOK)
		})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Zero(t, bl.inflight.Load(), "the mark is released at finish")
	})

	t.Run("past the per-request maximum is 413", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 64<<10, time.Minute)
		var err error
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`)), func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			s := stackOf(t, r)
			assert.NoError(t, s.ChargeStack(32<<10))
			err = s.ChargeStack(64<<10 + 1)
			assert.ErrorIs(t, s.ChargeStack(1<<20), requestbudget.ErrExhausted, "a refused request accepts no more")
		})
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
		assertBodyRefusal(t, rec, http.StatusRequestEntityTooLarge, "request body is too large to process")
		require.Zero(t, bl.inflight.Load())
	})

	t.Run("past the shared budget is 503 after the wait", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 64<<10, time.Minute)
		bl.wait = 10 * time.Millisecond
		var err error
		rec := serveBL(bl, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`)), func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			left := 64<<10 - bl.inflight.Load()
			require.True(t, bl.sem.TryAcquire(left-100))
			defer bl.sem.Release(left - 100)
			err = stackOf(t, r).ChargeStack(200)
		})
		require.ErrorIs(t, err, requestbudget.ErrExhausted)
		assertBodyRefusal(t, rec, http.StatusServiceUnavailable, "server is busy, retry later")
		require.Zero(t, bl.inflight.Load())
	})

	t.Run("8 concurrent requests release every byte", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(64<<10, 8<<20, time.Minute)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				serveBL(bl, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("x"), 1+i*997))), func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					s, tr := stackOf(t, r), transientOf(t, r)
					var inner sync.WaitGroup
					for j := range 4 {
						inner.Go(func() {
							_ = s.ChargeStack(int64(j+1) * 3000)
							_ = tr.ChargeTransient(int64(j+1) * 1000)
						})
					}
					inner.Wait()
					w.WriteHeader(http.StatusOK)
				})
			})
		}
		wg.Wait()
		require.Zero(t, bl.inflight.Load())
	})

	// handlers answer after reading the body; stacked ones charge a stack mark
	// first. over charges a mark past the per-request maximum, so the layer
	// refuses the request.
	handler := func(stacked, over bool, answer func(w http.ResponseWriter)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if over {
				_ = stackOf(t, r).ChargeStack(1 << 40)
				return
			}
			if stacked {
				_ = stackOf(t, r).ChargeStack(64 << 10)
			}
			answer(w)
		}
	}
	written := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
	}
	cases := []struct {
		name        string
		h           http.HandlerFunc
		status      int
		closeOnHTTP bool
	}{
		{"a stacked written answer", handler(true, false, written), http.StatusCreated, true},
		{"a stacked answer from Write alone", handler(true, false, func(w http.ResponseWriter) { _, _ = w.Write([]byte("ok")) }), http.StatusOK, true},
		{"a stacked flushed answer", handler(true, false, func(w http.ResponseWriter) { w.(http.Flusher).Flush() }), http.StatusOK, true},
		{"a stacked implicit answer", handler(true, false, func(http.ResponseWriter) {}), http.StatusOK, true},
		{"a refused stack mark", handler(false, true, nil), http.StatusRequestEntityTooLarge, true},
		{"an answer without a stack mark", handler(false, false, written), http.StatusCreated, false},
	}
	for _, p := range stallProtos() {
		for _, tc := range cases {
			t.Run(p.name+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				bl := newBodyLimit(1<<20, 4<<20, time.Minute)
				srv, client := startStallServer(t, p, bl, tc.h)
				var reused atomic.Bool

				// The first request on a fresh connection gets the case's answer.
				req, err := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"a":1}`))
				require.NoError(t, err)
				resp, err := client.Do(reusedConn(req, &reused))
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, p.major, resp.ProtoMajor)
				require.Equal(t, tc.status, resp.StatusCode)
				want := tc.closeOnHTTP && p.major == 1
				assert.Equal(t, want, resp.Close, "Connection: close on the answer")
				if p.major == 2 {
					assert.Empty(t, resp.Header.Get("Connection"))
				}

				// A second request reuses the connection unless the first closed it.
				req, err = http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"a":1}`))
				require.NoError(t, err)
				resp, err = client.Do(reusedConn(req, &reused))
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, !want, reused.Load(), "the second request reuses the connection")
				require.Zero(t, bl.inflight.Load())
			})
		}
	}
}

// writeBlockListener hands out conns whose Write passes the first allow bytes
// and then blocks until the write deadline passes or the conn is closed. A
// response tail therefore waits on the peer exactly as it does on a client
// that has stopped reading, whatever the kernel's buffer sizes (N1).
type writeBlockListener struct {
	net.Listener
	allow int
}

func (l writeBlockListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &writeBlockConn{Conn: c, left: l.allow, changed: make(chan struct{}), closed: make(chan struct{})}, nil
}

type writeBlockConn struct {
	net.Conn
	mu       sync.Mutex
	left     int
	deadline time.Time
	changed  chan struct{}
	closed   chan struct{}
	once     sync.Once
}

func (c *writeBlockConn) SetWriteDeadline(d time.Time) error {
	c.mu.Lock()
	c.deadline = d
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(d)
}

func (c *writeBlockConn) SetDeadline(d time.Time) error {
	_ = c.SetWriteDeadline(d)
	return c.Conn.SetReadDeadline(d)
}

func (c *writeBlockConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *writeBlockConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	n := min(len(p), c.left)
	c.left -= n
	c.mu.Unlock()
	if n > 0 {
		if w, err := c.Conn.Write(p[:n]); err != nil {
			return w, err
		}
	}
	if n == len(p) {
		return n, nil
	}
	for {
		c.mu.Lock()
		d, changed := c.deadline, c.changed
		c.mu.Unlock()
		var expire <-chan time.Time
		var timer *time.Timer
		if !d.IsZero() {
			wait := time.Until(d)
			if wait <= 0 {
				return n, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(wait)
			expire = timer.C
		}
		select {
		case <-expire:
			return n, os.ErrDeadlineExceeded
		case <-changed:
			if timer != nil {
				timer.Stop()
			}
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return n, net.ErrClosed
		}
	}
}

// goroutineID returns the calling goroutine's id from its stack header.
func goroutineID() string {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	id, _, _ := strings.Cut(strings.TrimPrefix(string(buf), "goroutine "), " ")
	return id
}

// goroutineStack returns the stack of the goroutine with the given id, or ""
// once it has ended.
func goroutineStack(id string) string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.HasPrefix(g, "goroutine "+id+" ") {
			return g
		}
	}
	return ""
}

// TestBodyLimitTailDeadline (B1, C5, AC-3): after the handler returns, the
// answer's tail left in net/http's buffers is flushed under a deadline, so a
// peer that stops reading cannot hold the request goroutine, its grown stack
// or its stream past the stall once the charge is released. A deadline armed
// for one request never cuts the next on a keep-alive HTTP/1 connection,
// because the layer clears it on entry. The cases run in parallel (N2) with
// the stall at 200 ms. Time budget: 2 s.
func TestBodyLimitTailDeadline(t *testing.T) {
	t.Parallel()
	const stall = 200 * time.Millisecond

	small := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}
	refused := func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_ = stackOf(t, r).ChargeStack(1 << 40)
	}

	for _, tc := range []struct {
		name string
		body string
		h    http.HandlerFunc
	}{
		{"a small charged answer", `{"a":1}`, small},
		// Nothing is written, so finish has nothing to flush: net/http writes
		// the implicit answer after the handler, under the deadline finish arms.
		{"an unwritten answer", `{"a":1}`, func(_ http.ResponseWriter, r *http.Request) { _, _ = io.ReadAll(r.Body) }},
		{"a refusal written after the handler", `{"a":1}`, refused},
		{"an early 413 for a declared length past the limit", strings.Repeat("x", 2048), small},
	} {
		t.Run("HTTP/1: "+tc.name+" to a peer that never reads closes within the stall", func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(1024, 64<<10, stall)
			n := negroni.New(bl)
			n.UseHandlerFunc(tc.h)
			srv := httptest.NewUnstartedServer(n)
			srv.Listener = writeBlockListener{Listener: srv.Listener}
			closed := make(chan struct{})
			var once sync.Once
			srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
				if s == http.StateClosed {
					once.Do(func() { close(closed) })
				}
			}
			srv.Start()
			t.Cleanup(srv.Close)
			t.Cleanup(srv.CloseClientConnections)

			// A raw client sends one request and never reads the answer; the
			// listener blocks every server write, as a full peer window would.
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(tc.body), tc.body)
			require.NoError(t, err)

			select {
			case <-closed:
			case <-time.After(stall + time.Second):
				t.Fatal("the server connection is still open after stall + 1 s")
			}
		})
	}

	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
	}{
		{"a small charged answer", small},
		{"a refusal", refused},
	} {
		t.Run("HTTP/2: "+tc.name+" on a 1-byte stream window ends its goroutine within the stall", func(t *testing.T) {
			t.Parallel()
			bl := newBodyLimit(1024, 64<<10, stall)
			ids := make(chan string, 1)
			n := negroni.New(bl)
			n.UseHandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ids <- goroutineID()
				tc.h(w, r)
			})
			srv := httptest.NewUnstartedServer(n)
			srv.EnableHTTP2 = true
			srv.StartTLS()
			t.Cleanup(srv.Close)
			client := srv.Client()
			tr := client.Transport.(*http.Transport)
			// The transport advertises SETTINGS_INITIAL_WINDOW_SIZE 1 (the
			// floor), so the server can send one byte of the answer.
			tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 1}
			t.Cleanup(client.CloseIdleConnections)

			// The answer's headers arrive; its body is never read.
			resp, err := client.Post(srv.URL, "application/json", strings.NewReader(`{"a":1}`))
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			require.Equal(t, 2, resp.ProtoMajor)
			id := <-ids

			deadline := time.Now().Add(stall + time.Second)
			var g string
			for {
				g = goroutineStack(id)
				if !strings.Contains(g, "handlerDone") && !strings.Contains(g, "finishRequest") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the request goroutine still waits on the peer after stall + 1 s:\n%s", g)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}

	t.Run("HTTP/1 keep-alive: a deadline armed for a body request never cuts the next answer", func(t *testing.T) {
		t.Parallel()
		bl := newBodyLimit(1024, 64<<10, stall)
		srv, client := startStallServer(t, stallProtos()[0], bl, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				small(w, r)
				return
			}
			for range 8 {
				_, _ = w.Write(bytes.Repeat([]byte("s"), 1024))
				w.(http.Flusher).Flush()
				time.Sleep(stall / 4)
			}
		})
		var reused atomic.Bool

		// A body request arms the tail deadline as it finishes.
		resp, err := client.Post(srv.URL, "application/json", strings.NewReader(`{"a":1}`))
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())

		// The next request on the same connection streams for twice the stall
		// and still gets every byte.
		req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err = client.Do(reusedConn(req, &reused))
		require.NoError(t, err)
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.True(t, reused.Load(), "the GET runs on the body request's connection")
		require.Len(t, got, 8*1024)
	})
}
