package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func performHostAPIRequest(t *testing.T, method string, path string, body any) *httptest.ResponseRecorder {
	t.Helper()

	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("failed to marshal request body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}

	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	if path == "/v1/hosts" {
		handleHostsRoot(rr, req)
		return rr
	}

	handleHostsByPath(rr, req)
	return rr
}

func TestHostAPIE2E_CRUDAndUsage(t *testing.T) {
	setupTenantCheckE2EDB(t)

	createResp := performHostAPIRequest(t, http.MethodPost, "/v1/hosts", map[string]any{
		"host":          "api.example.test",
		"backendTarget": "/run/backend-api.sock",
		"quota24h":      int64(1000),
		"quota28d":      int64(5000),
	})
	if createResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, createResp.Code, createResp.Body.String())
	}

	getResp := performHostAPIRequest(t, http.MethodGet, "/v1/hosts/api.example.test", nil)
	if getResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, getResp.Code, getResp.Body.String())
	}

	listResp := performHostAPIRequest(t, http.MethodGet, "/v1/hosts", nil)
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, listResp.Code, listResp.Body.String())
	}

	endpointResp := performHostAPIRequest(t, http.MethodPatch, "/v1/hosts/api.example.test/endpoint", map[string]any{
		"backendTarget": "/run/backend-updated.sock",
	})
	if endpointResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, endpointResp.Code, endpointResp.Body.String())
	}

	quotaResp := performHostAPIRequest(t, http.MethodPatch, "/v1/hosts/api.example.test/quota", map[string]any{
		"quota24h": int64(2000),
		"quota28d": int64(7000),
	})
	if quotaResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, quotaResp.Code, quotaResp.Body.String())
	}

	disableResp := performHostAPIRequest(t, http.MethodPost, "/v1/hosts/api.example.test/disable", nil)
	if disableResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, disableResp.Code, disableResp.Body.String())
	}

	enableResp := performHostAPIRequest(t, http.MethodPost, "/v1/hosts/api.example.test/enable", nil)
	if enableResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, enableResp.Code, enableResp.Body.String())
	}

	_, err := db.Exec(`UPDATE http SET in_total = 111, out_total = 222, in_24h = 11, out_24h = 22, in_28d = 33, out_28d = 44 WHERE host = ?`, "api.example.test")
	if err != nil {
		t.Fatalf("failed to seed usage values: %v", err)
	}

	usageResp := performHostAPIRequest(t, http.MethodGet, "/v1/hosts/api.example.test/usage", nil)
	if usageResp.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d (%s)", http.StatusOK, usageResp.Code, usageResp.Body.String())
	}

	var usage map[string]any
	if err := json.Unmarshal(usageResp.Body.Bytes(), &usage); err != nil {
		t.Fatalf("failed to unmarshal usage response: %v", err)
	}

	if got := usage["outTotal"]; got != float64(222) {
		t.Fatalf("expected outTotal %v, got %v", 222, got)
	}
}

func TestHostAPIE2E_MutationsClearCache(t *testing.T) {
	setupTenantCheckE2EDB(t)

	_, err := db.Exec(`INSERT INTO http (host, backend_target, active, quota_24h, quota_28d) VALUES (?, ?, 1, 1000, 1000)`,
		"cache.example.test", "/run/backend-cache.sock")
	if err != nil {
		t.Fatalf("failed to seed host: %v", err)
	}

	_ = performTenantCheckRequest(t, "cache.example.test")

	cacheMutex.RLock()
	_, foundBefore := authCache["cache.example.test"]
	cacheMutex.RUnlock()
	if !foundBefore {
		t.Fatal("expected host to be present in cache before mutation")
	}

	_ = performHostAPIRequest(t, http.MethodPatch, "/v1/hosts/cache.example.test/endpoint", map[string]any{
		"backendTarget": "/run/backend-cache-updated.sock",
	})

	cacheMutex.RLock()
	_, foundAfterEndpointUpdate := authCache["cache.example.test"]
	cacheMutex.RUnlock()
	if foundAfterEndpointUpdate {
		t.Fatal("expected endpoint mutation to clear cache")
	}

	_ = performTenantCheckRequest(t, "cache.example.test")
	_ = performHostAPIRequest(t, http.MethodPatch, "/v1/hosts/cache.example.test/quota", map[string]any{
		"quota24h": int64(2000),
		"quota28d": int64(3000),
	})

	cacheMutex.RLock()
	_, foundAfterQuotaUpdate := authCache["cache.example.test"]
	cacheMutex.RUnlock()
	if foundAfterQuotaUpdate {
		t.Fatal("expected quota mutation to clear cache")
	}
}
