package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

func setupTenantCheckE2EDB(t *testing.T) {
	t.Helper()

	tmpDB := filepath.Join(t.TempDir(), "quota-e2e.db")
	testDB, err := sql.Open("sqlite", tmpDB)
	if err != nil {
		t.Fatalf("failed to open test sqlite db: %v", err)
	}

	if db != nil {
		_ = db.Close()
	}
	db = testDB
	t.Cleanup(func() {
		_ = testDB.Close()
	})

	authCache = make(map[string]CacheItem)
	cacheMutex = sync.RWMutex{}

	initSchema()
}

func performTenantCheckRequest(t *testing.T, host string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/v1/tenant-check", nil)
	req.Header.Set("X-Forwarded-Host", host)

	rr := httptest.NewRecorder()
	handleTenantCheck(rr, req)
	return rr
}

func TestTenantCheckE2E_HostNotConfigured(t *testing.T) {
	setupTenantCheckE2EDB(t)

	rr := performTenantCheckRequest(t, "missing.example.test")

	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected status %d, got %d", http.StatusNotFound, rr.Code)
	}

	if !strings.Contains(rr.Body.String(), http.StatusText(http.StatusNotFound)) {
		t.Fatalf("expected body to contain %q, got %q", http.StatusText(http.StatusNotFound), rr.Body.String())
	}
}

func TestTenantCheckE2E_HostOverQuota(t *testing.T) {
	setupTenantCheckE2EDB(t)

	_, err := db.Exec(`INSERT INTO http (host, backend_target, active, quota_24h, out_24h)
		VALUES (?, ?, 1, 100, 101)`, "overquota.example.test", "/run/backend-overquota.sock")
	if err != nil {
		t.Fatalf("failed to seed over-quota host: %v", err)
	}

	rr := performTenantCheckRequest(t, "overquota.example.test")

	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status %d, got %d", http.StatusServiceUnavailable, rr.Code)
	}

	if !strings.Contains(rr.Body.String(), "bandwidth allowance") {
		t.Fatalf("expected body to contain %q, got %q", "bandwidth allowance", rr.Body.String())
	}
}

func TestTenantCheckE2E_HostConfiguredAndServingTraffic(t *testing.T) {
	setupTenantCheckE2EDB(t)

	const backendTarget = "/run/backend-ok.sock"
	_, err := db.Exec(`INSERT INTO http (host, backend_target, active, quota_24h, out_24h)
		VALUES (?, ?, 1, 1000, 100)`, "ok.example.test", backendTarget)
	if err != nil {
		t.Fatalf("failed to seed configured host: %v", err)
	}

	rr := performTenantCheckRequest(t, "ok.example.test")

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rr.Code)
	}

	if got := rr.Header().Get("X-Backend-Target"); got != backendTarget {
		t.Fatalf("expected X-Backend-Target %q, got %q", backendTarget, got)
	}
}
