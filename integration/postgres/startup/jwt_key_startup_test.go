// Package startup runs the real prestd binary with bad configurations to
// prove it refuses to start (GHSA-6rr5-r952-c2c2). The failure happens in
// config.Load, before any database or route is touched.
package startup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	key32 = "0123456789abcdef0123456789abcdef"         // 32 bytes, HS256 minimum
	key64 = "0123456789abcdef0123456789abcdef" + key32 // 64 bytes, HS512 minimum
)

// runPrestd executes the prestd binary with a clean environment so nothing
// from the tests container (PREST_*) leaks in. It returns exit code and stderr.
func runPrestd(t *testing.T, bin string, args []string, env []string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		// A missing config file makes prestd use only the env vars below.
		"PREST_CONF=" + filepath.Join(t.TempDir(), "missing.toml"),
	}, env...)
	var stderr, stdout bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stdout

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("prestd did not exit within 30s (it may be serving); stderr:\n%s", stderr.String())
	}
	if err == nil {
		return 0, stderr.String()
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("running %s: %v", bin, err)
	}
	return exitErr.ExitCode(), stderr.String()
}

// TestPrestdRefusesStartWithUnusableJWTKey runs the stack's prestd binary
// (PRESTD_BIN) under auth-enabled configs with an unusable JWT key and
// expects exit 1 with the config error logged; valid configs must still load.
func TestPrestdRefusesStartWithUnusableJWTKey(t *testing.T) {
	t.Parallel()
	bin := os.Getenv("PRESTD_BIN")
	if bin == "" {
		t.Skip("prestd binary not configured (PRESTD_BIN); run make test-integration-postgres")
	}

	tests := []struct {
		description string
		args        []string
		env         []string
		wantExit    int
		wantStderr  []string // all must appear
		notStderr   string   // must not appear when non-empty
	}{
		{
			description: "auth enabled and jwt.key unset: refuses to start, logs 'jwt.key is empty'",
			args:        []string{"version"},
			env:         []string{"PREST_AUTH_ENABLED=true"},
			wantExit:    1,
			wantStderr:  []string{"loading config", "jwt.key is empty"},
		},
		{
			description: "auth enabled and jwt.key empty string: refuses to start, logs 'jwt.key is empty'",
			args:        []string{"version"},
			env:         []string{"PREST_AUTH_ENABLED=true", "PREST_JWT_KEY="},
			wantExit:    1,
			wantStderr:  []string{"loading config", "jwt.key is empty"},
		},
		{
			description: "auth enabled and short key (8 bytes) for default HS256: refuses to start, logs 'shorter than the minimum'",
			args:        []string{"version"},
			env:         []string{"PREST_AUTH_ENABLED=true", "PREST_JWT_KEY=s3cr3t"},
			wantExit:    1,
			wantStderr:  []string{"loading config", "shorter than the minimum"},
		},
		{
			// 32 bytes is enough for HS256 but HS512 needs 64.
			description: "auth enabled, HS512 with a 32-byte key: refuses to start, logs 'shorter than the minimum'",
			args:        []string{"version"},
			env:         []string{"PREST_AUTH_ENABLED=true", "PREST_JWT_ALGO=HS512", "PREST_JWT_KEY=" + key32},
			wantExit:    1,
			wantStderr:  []string{"loading config", "shorter than the minimum"},
		},
		{
			// No subcommand is the serve path: exiting 1 with 'loading config'
			// shows the server never mounted routes or listened.
			description: "serve path (no subcommand), auth enabled and empty key: exits 1 before serving",
			args:        nil,
			env:         []string{"PREST_AUTH_ENABLED=true"},
			wantExit:    1,
			wantStderr:  []string{"loading config", "jwt.key is empty"},
		},
		{
			description: "control: auth enabled with a 32-byte HS256 key loads, exits 0",
			args:        []string{"version"},
			env:         []string{"PREST_AUTH_ENABLED=true", "PREST_JWT_KEY=" + key32},
			wantExit:    0,
			notStderr:   "loading config",
		},
		{
			description: "control: auth enabled, HS512 with a 64-byte key loads, exits 0",
			args:        []string{"version"},
			env:         []string{"PREST_AUTH_ENABLED=true", "PREST_JWT_ALGO=HS512", "PREST_JWT_KEY=" + key64},
			wantExit:    0,
			notStderr:   "loading config",
		},
		{
			// Auth off: a short key is cleared with a warning, not an error.
			description: "control: auth disabled with a short key still loads, exits 0",
			args:        []string{"version"},
			env:         []string{"PREST_AUTH_ENABLED=false", "PREST_JWT_KEY=s3cr3t"},
			wantExit:    0,
			notStderr:   "loading config",
		},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			code, stderr := runPrestd(t, bin, tc.args, tc.env)
			if code != tc.wantExit {
				t.Fatalf("exit code = %d, want %d; stderr:\n%s", code, tc.wantExit, stderr)
			}
			for _, want := range tc.wantStderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr missing %q; stderr:\n%s", want, stderr)
				}
			}
			if tc.notStderr != "" && strings.Contains(stderr, tc.notStderr) {
				t.Errorf("stderr unexpectedly contains %q; stderr:\n%s", tc.notStderr, stderr)
			}
		})
	}
}
