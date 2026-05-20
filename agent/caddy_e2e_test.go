//go:build e2e

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const caddyE2EPort = "18080"

func TestCaddyContainerForwardsTrafficThroughAgent(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeoutCause(t.Context(), 2*time.Minute, errors.New("caddy e2e test timeout"))
	t.Cleanup(cancel)

	if err := dockerAvailable(ctx); err != nil {
		t.Skipf("docker unavailable, skipping caddy e2e test: %v", err)
	}

	edgeStackDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("failed to resolve edge-stack directory: %v", err)
	}

	sharedDir := t.TempDir()
	dbDir := filepath.Join(sharedDir, "db")
	sockDir := filepath.Join(sharedDir, "socket")
	for _, dir := range []string{dbDir, sockDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("failed to create test dir %q: %v", dir, err)
		}
	}

	backendTarget := filepath.Join(sockDir, "backend.sock")
	stopBackend := startUnixBackendServer(t, backendTarget)
	t.Cleanup(stopBackend)

	seedQuotaDB(t, filepath.Join(dbDir, "quota.db"), backendTarget)

	composePath := filepath.Join(sharedDir, "docker-compose.e2e.yml")
	caddyfilePath := filepath.Join(sharedDir, "Caddyfile")
	writeFile(t, caddyfilePath, caddyE2ECaddyfile())
	writeFile(t, composePath, caddyE2ECompose(edgeStackDir, dbDir, sockDir, caddyfilePath))

	t.Cleanup(func() {
		_ = runComposeCommand(context.Background(), composePath, "down", "--remove-orphans", "--volumes")
	})

	if err := runComposeCommand(ctx, composePath, "up", "--build", "-d"); err != nil {
		t.Fatalf("failed to start e2e compose stack: %v", err)
	}

	waitForHTTPReady(t, ctx, "http://127.0.0.1:"+caddyE2EPort)

	t.Run("host not configured returns 404", func(t *testing.T) {
		res := sendTraffic(t, ctx, "missing.example.test")
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("expected %d, got %d", http.StatusNotFound, res.StatusCode)
		}
		if !strings.Contains(res.Body, "Not Found") {
			t.Fatalf("expected 404 body to contain %q, got %q", "Not Found", res.Body)
		}
	})

	t.Run("host over quota returns 503", func(t *testing.T) {
		res := sendTraffic(t, ctx, "overquota.example.test")
		if res.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected %d, got %d", http.StatusServiceUnavailable, res.StatusCode)
		}
		if !strings.Contains(res.Body, "Temporarily Unavailable") {
			t.Fatalf("expected 503 body to contain %q, got %q", "Site Overloaded", res.Body)
		}
	})

	t.Run("configured host is proxied through caddy", func(t *testing.T) {
		res := sendTraffic(t, ctx, "ok.example.test")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("expected %d, got %d (%s)", http.StatusOK, res.StatusCode, res.Body)
		}
		if !strings.Contains(res.Body, "backend-ok") {
			t.Fatalf("expected backend response body to contain %q, got %q", "backend-ok", res.Body)
		}
	})
}

type e2eResponse struct {
	StatusCode int
	Body       string
}

func sendTraffic(t *testing.T, ctx context.Context, host string) e2eResponse {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+caddyE2EPort+"/", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Host = host

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request through caddy failed: %v", err)
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}

	return e2eResponse{StatusCode: res.StatusCode, Body: string(body)}
}

func waitForHTTPReady(t *testing.T, ctx context.Context, url string) {
	t.Helper()

	for range 60 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("failed to create readiness request: %v", err)
		}
		req.Host = "missing.example.test"

		res, err := http.DefaultClient.Do(req)
		if err == nil {
			res.Body.Close()
			if res.StatusCode != http.StatusBadGateway {
				return
			}
		}

		select {
		case <-ctx.Done():
			t.Fatalf("timeout waiting for caddy readiness: %v", ctx.Err())
		case <-time.After(1 * time.Second):
		}
	}

	t.Fatal("caddy did not become ready")
}

func dockerAvailable(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "docker", "compose", "version")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker compose version failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runComposeCommand(ctx context.Context, composePath string, args ...string) error {
	fullArgs := append([]string{"compose", "-f", composePath}, args...)
	cmd := exec.CommandContext(ctx, "docker", fullArgs...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker %s failed: %w (%s)", strings.Join(fullArgs, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func seedQuotaDB(t *testing.T, dbPath string, backendTarget string) {
	t.Helper()

	dbConn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open sqlite db for seeding: %v", err)
	}
	defer dbConn.Close()

	if _, err := dbConn.Exec(`CREATE TABLE IF NOT EXISTS http (
		hostId INTEGER PRIMARY KEY AUTOINCREMENT,
		host TEXT UNIQUE,
		backend_target TEXT,
		active BOOLEAN DEFAULT 1,
		quota_28d INTEGER DEFAULT 0,
		quota_24h INTEGER DEFAULT 0,
		in_total INTEGER DEFAULT 0,
		out_total INTEGER DEFAULT 0,
		in_28d INTEGER DEFAULT 0,
		out_28d INTEGER DEFAULT 0,
		in_24h INTEGER DEFAULT 0,
		out_24h INTEGER DEFAULT 0
	);`); err != nil {
		t.Fatalf("failed to create schema: %v", err)
	}

	if _, err := dbConn.Exec(`INSERT INTO http (host, backend_target, active, quota_24h, out_24h)
		VALUES (?, ?, 1, 100, 101)`, "overquota.example.test", "unix/"+backendTarget); err != nil {
		t.Fatalf("failed to seed over quota row: %v", err)
	}

	if _, err := dbConn.Exec(`INSERT INTO http (host, backend_target, active, quota_24h, out_24h)
		VALUES (?, ?, 1, 1000, 100)`, "ok.example.test", "unix/"+backendTarget); err != nil {
		t.Fatalf("failed to seed allowed row: %v", err)
	}
}

func startUnixBackendServer(t *testing.T, socketPath string) func() {
	t.Helper()

	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("failed to start unix backend server: %v", err)
	}

	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("backend-ok"))
	})}

	go func() {
		_ = server.Serve(ln)
	}()

	return func() {
		_ = server.Shutdown(context.Background())
		_ = ln.Close()
		_ = os.Remove(socketPath)
	}
}

func writeFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write file %q: %v", path, err)
	}
}

func caddyE2ECompose(edgeStackDir string, dbDir string, sockDir string, caddyfilePath string) string {
	return fmt.Sprintf(`services:
  agent:
    image: golang:1.24-alpine
    working_dir: /src
    command: ["go", "run", "./main.go"]
    volumes:
      - %s/agent:/src
      - %s:/data
      - %s:/run/edge-agent

  caddy:
    image: caddy:2.7-alpine
    ports:
      - "%s:%s"
    volumes:
      - %s:/etc/caddy/Caddyfile:ro
      - %s:/run/edge-agent
    depends_on:
      - agent
`, edgeStackDir, dbDir, sockDir, caddyE2EPort, caddyE2EPort, caddyfilePath, sockDir)
}

func caddyE2ECaddyfile() string {
	return fmt.Sprintf(`{
	auto_https off
	admin off
}

:%s {
	forward_auth unix//run/edge-agent/agent.sock {
		uri /v1/tenant-check
	}
	reverse_proxy unix//run/edge-agent/backend.sock
}
`, caddyE2EPort)
}
