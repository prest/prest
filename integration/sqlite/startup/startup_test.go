// Package startup runs the real prestd binary of the stack (PRESTD_BIN): bad
// SQLite settings must stop it, and files that break while it serves must be
// answered without their paths.
package startup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

func prestdBinary(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("PRESTD_BIN")
	if bin == "" {
		t.Skip("prestd binary not configured (PRESTD_BIN); run make test-integration-sqlite")
	}
	return bin
}

// command builds a prestd run with a clean environment, so nothing from the
// tests container (PREST_*) leaks in.
func command(ctx context.Context, t *testing.T, dir, config string, env []string) *exec.Cmd {
	t.Helper()
	bin := prestdBinary(t)
	path := filepath.Join(t.TempDir(), "prest.toml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"PREST_CONF=" + path,
		"PREST_JWT_DEFAULT=false",
	}, env...)
	return cmd
}

// exitsWith runs prestd and returns its exit code and output.
func exitsWith(t *testing.T, dir, config string, env []string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := command(ctx, t, dir, config, append(env, "PREST_HTTP_PORT="+freePort(t)))
	var out bytes.Buffer
	cmd.Stderr, cmd.Stdout = &out, &out
	err := cmd.Run()
	require.NoError(t, ctx.Err(), "prestd did not exit (it may be serving):\n%s", out.String())
	if err == nil {
		return 0, out.String()
	}
	var exit *exec.ExitError
	require.True(t, errors.As(err, &exit), "%v", err)
	return exit.ExitCode(), out.String()
}

func freePort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return strconv.Itoa(port)
}

// seeded copies a seeded database to dir/name. The source is the read-only
// service's file, which nothing writes, so the copy is never half written.
func seeded(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(helpers.SQLiteDataDir(t), "prestd-readonly", "shop.db"))
	require.NoError(t, err)
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// Each bad setting stops prestd with a message that names the problem, and no
// database file is created.
func TestSQLiteStartupRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		description string
		config      string // %DIR% is the case's directory, holding good.db and junk.db
		env         []string
		want        []string
	}{
		{"missing file", "", []string{"PREST_ENGINE=sqlite", "PREST_SQLITE_PATH=%DIR%/absent.db"}, []string{"invalid sqlite configuration", "does not exist"}},
		{"directory as the file", "", []string{"PREST_ENGINE=sqlite", "PREST_SQLITE_PATH=%DIR%", "PREST_DB_DATABASE=shop"}, []string{"invalid sqlite configuration", "is a directory"}},
		{"not a database", "", []string{"PREST_ENGINE=sqlite", "PREST_SQLITE_PATH=%DIR%/junk.db"}, []string{"invalid sqlite configuration", "cannot be read as a database"}},
		{"no path at all", "", []string{"PREST_ENGINE=sqlite"}, []string{"sqlite.path"}},
		{"url with a host", "", []string{"PREST_ENGINE=sqlite", "PREST_DB_URL=sqlite://host%DIR%/good.db"}, []string{"must not have a host"}},
		{"url with an unknown option", "", []string{"PREST_ENGINE=sqlite", "PREST_DB_URL=sqlite://%DIR%/good.db?cache=shared"}, []string{"only the mode option"}},
		{"allowed databases", "", []string{"PREST_ENGINE=sqlite", "PREST_SQLITE_PATH=%DIR%/good.db", "PREST_DB_ALLOWED_DATABASES=other"}, []string{"pg.allowed_databases"}},
		{"entry with a password", "[[databases]]\nalias = \"a\"\nengine = \"sqlite\"\npath = \"%DIR%/good.db\"\npass = \"topsecret\"\n", nil, []string{"not accepted by sqlite", "pass"}},
		{"entry with a missing file", "[[databases]]\nalias = \"a\"\nengine = \"sqlite\"\npath = \"%DIR%/good.db\"\n[[databases]]\nalias = \"b\"\nengine = \"sqlite\"\npath = \"%DIR%/absent.db\"\n", nil, []string{"invalid sqlite configuration", "does not exist"}},
	} {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seeded(t, dir, "good.db")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "junk.db"), bytes.Repeat([]byte("junk "), 1000), 0o600))
			before := files(t, dir)
			replace := strings.NewReplacer("%DIR%", dir)
			env := make([]string, len(tc.env))
			for i, v := range tc.env {
				env[i] = replace.Replace(v)
			}
			code, out := exitsWith(t, dir, replace.Replace(tc.config), env)
			require.NotZero(t, code, out)
			for _, want := range tc.want {
				require.Contains(t, out, want)
			}
			require.NotContains(t, out, "topsecret")
			require.Equal(t, before, files(t, dir), "no file may be created")
		})
	}
}

type server struct{ base string }

// serve starts prestd with a registry of two copies of the seeded file, aliases
// a (the default) and b, and waits for /_health.
func serve(t *testing.T, dir string) server {
	t.Helper()
	config := "[access]\nrestrict = false\n"
	for _, alias := range []string{"a", "b"} {
		config += "[[databases]]\nalias = \"" + alias + "\"\nengine = \"sqlite\"\npath = \"" + filepath.Join(dir, alias+".db") + "\"\n"
	}
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := command(ctx, t, dir, config, []string{"PREST_ENGINE=sqlite", "PREST_HTTP_PORT=" + port})
	var out bytes.Buffer
	cmd.Stderr, cmd.Stdout = &out, &out
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(out.String())
		}
	})
	s := server{base: "http://127.0.0.1:" + port}
	require.Eventually(t, func() bool {
		resp, err := http.Get(s.base + "/_health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 20*time.Second, 50*time.Millisecond)
	return s
}

func (s server) do(t *testing.T, dir, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, s.base+path, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NotContains(t, string(out), dir, "no answer may name the file")
	return resp.StatusCode, strings.TrimSpace(string(out))
}

// A registry file overwritten with garbage while serving: its data and /show
// routes answer 503 without a path, the listing answers empty, /_ready fails
// whichever alias it is, and the other file keeps serving.
func TestSQLiteRegistryFileReplacedByGarbage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ victim, other string }{{"a", "b"}, {"b", "a"}} {
		t.Run("alias "+tc.victim, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seeded(t, dir, "a.db")
			seeded(t, dir, "b.db")
			s := serve(t, dir)
			for _, alias := range []string{"a", "b"} {
				status, body := s.do(t, dir, http.MethodGet, "/"+alias+"/main/items", "")
				require.Equal(t, http.StatusOK, status, body)
			}
			// Same inode, so the open connections see the garbage too.
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.victim+".db"), bytes.Repeat([]byte("garbage "), 20000), 0o600))

			for _, req := range []struct{ method, path, body string }{
				{http.MethodGet, "/" + tc.victim + "/main/items", ""},
				{http.MethodGet, "/show/" + tc.victim + "/main/items", ""},
				{http.MethodPost, "/" + tc.victim + "/main/items", `{"name":"x"}`},
			} {
				status, body := s.do(t, dir, req.method, req.path, req.body)
				require.Equal(t, http.StatusServiceUnavailable, status, "%s %s: %s", req.method, req.path, body)
				require.JSONEq(t, `{"error":"database unavailable"}`, body)
			}
			// Listings read a failed query as an empty result, as for every engine.
			status, body := s.do(t, dir, http.MethodGet, "/"+tc.victim+"/main", "")
			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, `[]`, body)
			// /_ready pings every alias, so one broken file fails the probe.
			status, body = s.do(t, dir, http.MethodGet, "/_ready", "")
			require.Equal(t, http.StatusServiceUnavailable, status, body)
			// /tables follows the default alias only.
			status, body = s.do(t, dir, http.MethodGet, "/tables", "")
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, tc.victim == "a", body == "[]", "/tables: %.200s", body)

			status, body = s.do(t, dir, http.MethodGet, "/"+tc.other+"/main/items", "")
			require.Equal(t, http.StatusOK, status, body)
		})
	}
}

// A rollback-journal file removed or renamed over while serving: a write is 503
// without a path, never lost silently, and the other alias keeps serving. Reads
// depend on which pooled connection serves them, so they are only logged (see
// DIFFERENCES.md, Limits).
func TestSQLiteRegistryFileRemovedRefusesWrites(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"removed", "renamed over"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seeded(t, dir, "a.db")
			victim := seeded(t, dir, "b.db")
			s := serve(t, dir)
			// The read leaves an open pooled connection on the old file.
			status, body := s.do(t, dir, http.MethodGet, "/b/main/items", "")
			require.Equal(t, http.StatusOK, status, body)
			if how == "removed" {
				require.NoError(t, os.Remove(victim))
			} else {
				junk := filepath.Join(dir, "junk")
				require.NoError(t, os.WriteFile(junk, bytes.Repeat([]byte("garbage "), 20000), 0o600))
				require.NoError(t, os.Rename(junk, victim))
			}
			for range 5 {
				status, body = s.do(t, dir, http.MethodPost, "/b/main/items", `{"name":"after"}`)
				require.Equal(t, http.StatusServiceUnavailable, status, body)
				require.JSONEq(t, `{"error":"database unavailable"}`, body)
			}
			for _, path := range []string{"/b/main/items", "/show/b/main/items", "/b/main", "/tables", "/_ready"} {
				status, body = s.do(t, dir, http.MethodGet, path, "")
				t.Logf("%s after the file was %s: %d %.100s", path, how, status, body)
			}
			status, body = s.do(t, dir, http.MethodGet, "/a/main/items", "")
			require.Equal(t, http.StatusOK, status, body)
		})
	}
}

// A file another process holds locked at startup is served lazily, like an
// unreachable server: 503 until the lock is gone.
func TestSQLiteRegistryLockedAtStartup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seeded(t, dir, "a.db")
	locked := seeded(t, dir, "b.db")
	unlock := lockExclusive(t, locked)
	s := serve(t, dir)

	for _, path := range []string{"/b/main/items", "/show/b/main/items"} {
		status, body := s.do(t, dir, http.MethodGet, path, "")
		require.Equal(t, http.StatusServiceUnavailable, status, body)
		require.JSONEq(t, `{"error":"database unavailable"}`, body)
	}
	status, body := s.do(t, dir, http.MethodGet, "/a/main/items", "")
	require.Equal(t, http.StatusOK, status, body)
	status, body = s.do(t, dir, http.MethodGet, "/databases", "")
	require.Equal(t, http.StatusOK, status, body)
	require.Contains(t, body, `"b"`)

	unlock()
	status, body = s.do(t, dir, http.MethodGet, "/b/main/items", "")
	require.Equal(t, http.StatusOK, status, body)
}
