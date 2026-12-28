package cmd

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prest/prest/v2/config"

	"github.com/gorilla/mux"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/stretchr/testify/require"
)

// freeAddr returns a currently-free loopback address.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// waitUntilServing blocks until addr accepts a TCP connection or the deadline.
func waitUntilServing(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server at %s never came up", addr)
}

// Regression: a non-root context path must not clobber the route-template span
// name. contextPathHandler uses StripPrefix (not http.ServeMux, which would set
// http.Request.Pattern and make otelhttp overwrite the name with "GET /").
func TestContextPathHandler_PreservesRouteSpanName(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	// Minimal stand-in for the real router: name the span by the matched route
	// template, exactly as router.otelRouteTagMiddleware does.
	r := mux.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if route := mux.CurrentRoute(req); route != nil {
				if tmpl, err := route.GetPathTemplate(); err == nil {
					trace.SpanFromContext(req.Context()).SetName(req.Method + " " + tmpl)
				}
			}
			next.ServeHTTP(w, req)
		})
	})
	r.HandleFunc("/{database}/{schema}/{table}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Mirror app wiring: otelhttp wraps the router, then the context-path mount.
	handler := contextPathHandler("/api", otelhttp.NewHandler(r, "prest"))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/mydb/public/users", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	ended := sr.Ended()
	require.Len(t, ended, 1)
	require.Equal(t, "GET /{database}/{schema}/{table}", ended[0].Name())
}

// Cancelling the context triggers a graceful shutdown and serveWithShutdown
// returns without error.
func TestServeWithShutdown_ContextCancellationShutsDown(t *testing.T) {
	addr := freeAddr(t)
	srv := &http.Server{Addr: addr, Handler: http.NotFoundHandler()}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveWithShutdown(ctx, &config.Prest{}, srv) }()

	waitUntilServing(t, addr)
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("serveWithShutdown did not return after context cancellation")
	}
}

// An unexpected serve failure (address already in use) is returned to the caller
// instead of being swallowed.
func TestServeWithShutdown_ServeErrorReturned(t *testing.T) {
	// Hold the port so ListenAndServe fails to bind.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	srv := &http.Server{Addr: ln.Addr().String(), Handler: http.NotFoundHandler()}
	err = serveWithShutdown(context.Background(), &config.Prest{}, srv)
	require.Error(t, err)
}

// A request still in flight past the grace period does not block shutdown: the
// grace period caps the wait and serveWithShutdown returns promptly.
func TestServeWithShutdown_ShutdownTimeout(t *testing.T) {
	prev := shutdownGracePeriod
	shutdownGracePeriod = 100 * time.Millisecond
	t.Cleanup(func() { shutdownGracePeriod = prev })

	addr := freeAddr(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var enterOnce sync.Once
	srv := &http.Server{
		Addr: addr,
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			enterOnce.Do(func() { close(entered) }) // signal the request reached the handler
			<-release
		}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveWithShutdown(ctx, &config.Prest{}, srv) }()
	waitUntilServing(t, addr)

	// Kick off a request that hangs in the handler.
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		if resp, err := client.Get("http://" + addr + "/"); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered // deterministically wait until the request is in-flight in the handler

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
		// Returned near the grace period, not blocked on the hung request.
		require.Less(t, time.Since(start), 2*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("serveWithShutdown blocked past the shutdown grace period")
	}
}

func TestServerReadTimeout(t *testing.T) {
	const readTimeout = 300 * time.Millisecond

	srv := newHTTPServer(":0", http.NotFoundHandler(), 7*time.Second)
	require.Equal(t, 7*time.Second, srv.ReadTimeout)
	require.Equal(t, 15*time.Second, srv.ReadHeaderTimeout)
	require.Equal(t, 120*time.Second, srv.IdleTimeout)
	require.Zero(t, srv.WriteTimeout)
	require.Equal(t, ":0", srv.Addr)

	start := func(t *testing.T, h http.Handler) string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		s := newHTTPServer(ln.Addr().String(), h, readTimeout)
		go func() { _ = s.Serve(ln) }()
		t.Cleanup(func() { _ = s.Close() })
		return ln.Addr().String()
	}

	t.Run("stalled body read errors and connection closes", func(t *testing.T) {
		readErr := make(chan error, 1)
		addr := start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			readErr <- err
		}))
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()
		began := time.Now()
		_, err = conn.Write([]byte("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nhello"))
		require.NoError(t, err)

		select {
		case err := <-readErr:
			require.Error(t, err)
			require.Less(t, time.Since(began), readTimeout+time.Second)
		case <-time.After(readTimeout + 2*time.Second):
			t.Fatal("body read did not fail within the read timeout")
		}
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
		_, err = io.ReadAll(conn)
		require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
	})

	t.Run("handler blocking after the body keeps its context", func(t *testing.T) {
		ctxErr := make(chan error, 1)
		addr := start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			time.Sleep(readTimeout + 200*time.Millisecond)
			ctxErr <- r.Context().Err()
			_, _ = w.Write([]byte("done"))
		}))
		resp, err := http.Post("http://"+addr, "text/plain", strings.NewReader("body"))
		require.NoError(t, err)
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, "done", string(got))
		require.NoError(t, <-ctxErr)
	})

	t.Run("response streamed after the read timeout arrives whole", func(t *testing.T) {
		addr := start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			for _, part := range []string{"a", "b", "c"} {
				time.Sleep(readTimeout / 2)
				_, _ = w.Write([]byte(part))
				w.(http.Flusher).Flush()
			}
		}))
		resp, err := http.Post("http://"+addr, "text/plain", strings.NewReader("body"))
		require.NoError(t, err)
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, "abc", string(got))
	})
}

func TestServerHTTP2ReceiveBuffers(t *testing.T) {
	srv := newHTTPServer(":0", http.NotFoundHandler(), time.Second)
	require.NotNil(t, srv.HTTP2)
	require.Equal(t, 65535, srv.HTTP2.MaxReceiveBufferPerConnection)
	require.Equal(t, 65535, srv.HTTP2.MaxReceiveBufferPerStream)
	require.Equal(t, 16384, srv.HTTP2.MaxReadFrameSize)
}

type countingBody struct {
	n       *atomic.Int64
	release <-chan struct{}
	chunk   []byte
}

func (b *countingBody) Read(p []byte) (int, error) {
	select {
	case <-b.release:
		return 0, io.EOF
	default:
	}
	n := copy(p, b.chunk)
	b.n.Add(int64(n))
	time.Sleep(time.Millisecond)
	return n, nil
}

func TestServerHTTP2UnreadBodyBounded(t *testing.T) {
	const streams = 4
	release := make(chan struct{})
	var releaseOnce sync.Once
	doRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer doRelease()
	var newConns atomic.Int64
	handlerRead := make(chan int64, streams)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		<-release
		n, _ := io.Copy(io.Discard, r.Body)
		handlerRead <- n
		w.WriteHeader(http.StatusNoContent)
	})
	ts := httptest.NewUnstartedServer(nil)
	ts.Config = newHTTPServer("", h, 5*time.Second)
	ts.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			newConns.Add(1)
		}
	}
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()
	client := ts.Client()

	resp, err := client.Get(ts.URL + "/warm")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, 2, resp.ProtoMajor)

	var sent [streams]atomic.Int64
	var wg sync.WaitGroup
	protos := make(chan int, streams)
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := &countingBody{n: &sent[i], release: release, chunk: make([]byte, 16384)}
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/post", body)
			resp, err := client.Do(req)
			if err != nil {
				protos <- 0
				return
			}
			resp.Body.Close()
			protos <- resp.ProtoMajor
		}(i)
	}

	total := func() int64 {
		var s int64
		for i := range sent {
			s += sent[i].Load()
		}
		return s
	}
	last, still := total(), time.Now()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if cur := total(); cur != last {
			last, still = cur, time.Now()
		} else if time.Since(still) >= 200*time.Millisecond {
			break
		}
	}
	consumed := total()
	t.Logf("consumed before release: %d", consumed)
	require.LessOrEqual(t, consumed, int64(65535+streams*16384+4096))
	require.EqualValues(t, 1, newConns.Load())

	doRelease()
	wg.Wait()
	for i := 0; i < streams; i++ {
		require.Equal(t, 2, <-protos)
	}
	var got int64
	for i := 0; i < streams; i++ {
		got += <-handlerRead
	}
	require.GreaterOrEqual(t, got, int64(0))
	require.LessOrEqual(t, got, total())
}
