package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	dbPath        = "/data/quota.db"
	parseInterval = 5 * time.Minute
	cacheDuration = 5 * time.Minute
)

var logPath = "/var/log/caddy/traffic.tsv"

type apiRoute struct {
	Path    string
	Methods []string
	Handler http.HandlerFunc
}

type HostConfig struct {
	HostID        int
	Host          string
	BackendTarget string
	Active        bool
	Quota28d      int64
	Quota24h      int64
	InTotal       int64
	OutTotal      int64
	In28d         int64
	Out28d        int64
	In24h         int64
	Out24h        int64
}

type CacheItem struct {
	Status        int
	BackendTarget string
	Expiration    time.Time
}

var (
	db         *sql.DB
	authCache  = make(map[string]CacheItem)
	cacheMutex sync.RWMutex
	logStates  = make(map[string]logReadState)
)

type logReadState struct {
	Size    int64
	ModTime time.Time
}

type logDelta struct {
	In  int64
	Out int64
}

type hostHourKey struct {
	Domain string
	Hour   string
}

const agentSocketPath = "/run/edge-agent/agent.sock"

func main() {
	var err error
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		log.Fatalf("Failed to establish SQLite Engine: %v", err)
	}
	defer db.Close()

	initSchema()

	go startLogParser()

	registerAPIRoutes(http.DefaultServeMux)

	socketDir := filepath.Dir(agentSocketPath)
	if err := os.MkdirAll(socketDir, 0o755); err != nil {
		log.Fatalf("Failed to create agent socket directory %q: %v", socketDir, err)
	}

	if err := os.RemoveAll(agentSocketPath); err != nil {
		log.Fatalf("Failed to remove stale agent socket %q: %v", agentSocketPath, err)
	}

	listener, err := net.Listen("unix", agentSocketPath)
	if err != nil {
		log.Fatalf("Failed to listen on unix socket %q: %v", agentSocketPath, err)
	}
	defer listener.Close()

	if err := os.Chmod(agentSocketPath, 0o666); err != nil {
		log.Fatalf("Failed to set permissions on agent socket %q: %v", agentSocketPath, err)
	}

	log.Printf("Advanced Quota Forward-Auth Engine online on unix socket %s...", agentSocketPath)
	log.Fatal(http.Serve(listener, nil))
}

func registerAPIRoutes(mux *http.ServeMux) {
	for _, route := range apiRoutes() {
		mux.HandleFunc(route.Path, route.Handler)
	}
}

func apiRoutes() []apiRoute {
	return []apiRoute{
		{Path: "/v1/tenant-check", Methods: []string{http.MethodGet}, Handler: handleTenantCheck},
		{Path: "/v1/tls-check", Methods: []string{http.MethodGet}, Handler: handleTLSCheck},
		{Path: "/v1/hosts", Methods: []string{http.MethodGet, http.MethodPost}, Handler: handleHostsRoot},
		{Path: "/v1/hosts/{host}", Methods: []string{http.MethodGet}, Handler: handleHostsByPath},
		{Path: "/v1/hosts/{host}/endpoint", Methods: []string{http.MethodPatch}, Handler: handleHostsByPath},
		{Path: "/v1/hosts/{host}/quota", Methods: []string{http.MethodPatch}, Handler: handleHostsByPath},
		{Path: "/v1/hosts/{host}/enable", Methods: []string{http.MethodPost}, Handler: handleHostsByPath},
		{Path: "/v1/hosts/{host}/disable", Methods: []string{http.MethodPost}, Handler: handleHostsByPath},
		{Path: "/v1/hosts/{host}/usage", Methods: []string{http.MethodGet}, Handler: handleHostsByPath},
	}
}

func initSchema() {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS http (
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
	);`)
	if err != nil {
		log.Fatalf("Schema error (http table): %v", err)
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS http_now (
		hostId INTEGER PRIMARY KEY,
		last_update TEXT,
		in_bytes INTEGER DEFAULT 0,
		out_bytes INTEGER DEFAULT 0
	);`)
	if err != nil {
		log.Fatalf("Schema error (http_now table): %v", err)
	}

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS http_history (
		hostId INTEGER,
		hour TEXT,
		in_bytes INTEGER DEFAULT 0,
		out_bytes INTEGER DEFAULT 0,
		PRIMARY KEY(hostId, hour)
	);`)
	if err != nil {
		log.Fatalf("Schema error (http_history table): %v", err)
	}
}

func handleTLSCheck(w http.ResponseWriter, r *http.Request) {
	domain := r.URL.Query().Get("domain")
	if domain == "" {
		http.Error(w, "Bad Request - Domain missing", http.StatusBadRequest)
	}

	status, _ := lookupDomainStatus(domain)
	if status == http.StatusOK || status == http.StatusServiceUnavailable || status == http.StatusForbidden {
		w.WriteHeader(http.StatusOK)
		return
	}

	http.NotFound(w, r)
}

func requestDomain(r *http.Request) (string, bool) {
	domain := r.Header.Get("X-Forwarded-Host")
	if domain == "" {
		domain = r.Header.Get("Host")
	}
	if domain == "" {
		return "", false
	}

	return domain, true
}

func lookupDomainStatus(domain string) (int, HostConfig) {
	cacheMutex.RLock()
	cached, found := cacheLookup(domain)
	cacheMutex.RUnlock()

	if found {
		return cached.Status, HostConfig{BackendTarget: cached.BackendTarget}
	}

	var h HostConfig
	err := db.QueryRow(`SELECT hostId, host, backend_target, active, quota_28d, quota_24h, in_total, out_total, in_28d, out_28d, in_24h, out_24h
		FROM http WHERE host = ?`, domain).Scan(
		&h.HostID, &h.Host, &h.BackendTarget, &h.Active, &h.Quota28d, &h.Quota24h,
		&h.InTotal, &h.OutTotal, &h.In28d, &h.Out28d, &h.In24h, &h.Out24h,
	)

	status := http.StatusOK

	if err == sql.ErrNoRows {
		status = http.StatusNotFound
	} else if err != nil {
		log.Printf("Fail-open protection triggered for lookups on %s: %v", domain, err)
		return http.StatusOK, HostConfig{}
	} else if !h.Active {
		status = http.StatusForbidden
	} else if (h.Quota24h > 0 && h.Out24h > h.Quota24h) || (h.Quota28d > 0 && h.Out28d > h.Quota28d) {
		status = http.StatusServiceUnavailable
	}

	cacheMutex.Lock()
	authCache[domain] = CacheItem{
		Status:        status,
		BackendTarget: h.BackendTarget,
		Expiration:    time.Now().Add(cacheDuration),
	}
	cacheMutex.Unlock()

	return status, h
}

func handleTenantCheck(w http.ResponseWriter, r *http.Request) {
	domain, ok := requestDomain(r)
	if !ok {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	status, h := lookupDomainStatus(domain)
	if status != http.StatusOK {
		renderTenantError(w, status)
		return
	}

	if h.BackendTarget != "" {
		w.Header().Set("X-Backend-Target", h.BackendTarget)
	}
	w.WriteHeader(http.StatusOK)
}

func cacheLookup(domain string) (CacheItem, bool) {
	item, exists := authCache[domain]
	if !exists || time.Now().After(item.Expiration) {
		return CacheItem{}, false
	}
	return item, true
}

func renderTenantError(w http.ResponseWriter, status int) {
	html := tenantErrorHTML(status)
	if html == "" {
		http.Error(w, http.StatusText(status), status)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, html)
}

func tenantErrorHTML(status int) string {
	switch status {
	case http.StatusForbidden:
		return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>Site Inactive</title>
  <style>
    :root { color-scheme: light dark; }
    body {
      margin: 0;
      font-family: Inter, system-ui, -apple-system, Segoe UI, Roboto, sans-serif;
      background: linear-gradient(160deg, #171717, #202a44);
      min-height: 100vh;
      display: grid;
      place-items: center;
    }
    .card {
      max-width: 36rem;
      margin: 1rem;
      padding: 2rem;
      border-radius: 1rem;
      background: rgba(255, 255, 255, 0.94);
      color: #111827;
      box-shadow: 0 10px 30px rgba(0, 0, 0, 0.25);
    }
    h1 { margin-top: 0; font-size: 1.6rem; }
    p { line-height: 1.6; margin-bottom: 0; }
  </style>
</head>
<body>
  <main class="card">
    <h1>This site is currently inactive</h1>
    <p>Please contact the site owner or check back later.</p>
  </main>
</body>
</html>`
	case http.StatusServiceUnavailable:
		return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>Temporarily Unavailable</title>
  <style>
    :root { color-scheme: light dark; }
    body {
      margin: 0;
      font-family: Inter, system-ui, -apple-system, Segoe UI, Roboto, sans-serif;
      background: linear-gradient(160deg, #1f2937, #0d9488);
      min-height: 100vh;
      display: grid;
      place-items: center;
    }
    .card {
      max-width: 36rem;
      margin: 1rem;
      padding: 2rem;
      border-radius: 1rem;
      background: rgba(255, 255, 255, 0.94);
      color: #111827;
      box-shadow: 0 10px 30px rgba(0, 0, 0, 0.25);
    }
    h1 { margin-top: 0; font-size: 1.6rem; }
    p { line-height: 1.6; margin-bottom: 0; }
  </style>
</head>
<body>
  <main class="card">
    <h1>Temporarily unavailable</h1>
    <p>This site has exceeded its bandwidth allowance. Please try again later.</p>
  </main>
</body>
</html>`
	default:
		return ""
	}
}

type hostRequest struct {
	Host          string `json:"host"`
	BackendTarget string `json:"backendTarget"`
	Quota24h      int64  `json:"quota24h"`
	Quota28d      int64  `json:"quota28d"`
	Active        *bool  `json:"active"`
}

type hostResponse struct {
	HostID        int    `json:"hostId"`
	Host          string `json:"host"`
	BackendTarget string `json:"backendTarget"`
	Active        bool   `json:"active"`
	Quota24h      int64  `json:"quota24h"`
	Quota28d      int64  `json:"quota28d"`
}

type usageResponse struct {
	HostID   int    `json:"hostId"`
	Host     string `json:"host"`
	InTotal  int64  `json:"inTotal"`
	OutTotal int64  `json:"outTotal"`
	In24h    int64  `json:"in24h"`
	Out24h   int64  `json:"out24h"`
	In28d    int64  `json:"in28d"`
	Out28d   int64  `json:"out28d"`
}

func handleHostsRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		createHost(w, r)
	case http.MethodGet:
		listHosts(w)
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func handleHostsByPath(w http.ResponseWriter, r *http.Request) {
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/hosts/")
	if !ok || path == "" {
		http.NotFound(w, r)
		return
	}

	parts := strings.Split(path, "/")
	host := parts[0]

	if host == "" {
		http.Error(w, "host is required", http.StatusBadRequest)
		return
	}

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		getHost(w, host)
		return
	}

	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}

	switch parts[1] {
	case "endpoint":
		if r.Method != http.MethodPatch {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		updateHostEndpoint(w, r, host)
	case "quota":
		if r.Method != http.MethodPatch {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		updateHostQuota(w, r, host)
	case "enable":
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		setHostActive(w, host, true)
	case "disable":
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		setHostActive(w, host, false)
	case "usage":
		if r.Method != http.MethodGet {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		getHostUsage(w, host)
	default:
		http.NotFound(w, r)
	}
}

func createHost(w http.ResponseWriter, r *http.Request) {
	var req hostRequest
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if req.Host == "" {
		http.Error(w, "host is required", http.StatusBadRequest)
		return
	}

	active := true
	if req.Active != nil {
		active = *req.Active
	}

	_, err := db.Exec(`INSERT INTO http (host, backend_target, active, quota_24h, quota_28d) VALUES (?, ?, ?, ?, ?)`,
		req.Host, req.BackendTarget, active, req.Quota24h, req.Quota28d)
	if err != nil {
		http.Error(w, "failed to create host", http.StatusInternalServerError)
		return
	}

	clearHostCache(req.Host)
	getHost(w, req.Host)
}

func listHosts(w http.ResponseWriter) {
	rows, err := db.Query(`SELECT hostId, host, backend_target, active, quota_24h, quota_28d FROM http ORDER BY host ASC`)
	if err != nil {
		http.Error(w, "failed to list hosts", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	hosts := make([]hostResponse, 0)
	for rows.Next() {
		var item hostResponse
		if err := rows.Scan(&item.HostID, &item.Host, &item.BackendTarget, &item.Active, &item.Quota24h, &item.Quota28d); err != nil {
			http.Error(w, "failed to list hosts", http.StatusInternalServerError)
			return
		}
		hosts = append(hosts, item)
	}

	writeJSON(w, http.StatusOK, map[string]any{"items": hosts})
}

func getHost(w http.ResponseWriter, host string) {
	var item hostResponse
	err := db.QueryRow(`SELECT hostId, host, backend_target, active, quota_24h, quota_28d FROM http WHERE host = ?`, host).
		Scan(&item.HostID, &item.Host, &item.BackendTarget, &item.Active, &item.Quota24h, &item.Quota28d)
	if err == sql.ErrNoRows {
		http.Error(w, "host not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "failed to get host", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, item)
}

func updateHostEndpoint(w http.ResponseWriter, r *http.Request, host string) {
	var req struct {
		BackendTarget string `json:"backendTarget"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !updateHost(w, host, `UPDATE http SET backend_target = ? WHERE host = ?`, req.BackendTarget, host) {
		return
	}

	clearHostCache(host)
	getHost(w, host)
}

func updateHostQuota(w http.ResponseWriter, r *http.Request, host string) {
	var req struct {
		Quota24h int64 `json:"quota24h"`
		Quota28d int64 `json:"quota28d"`
	}
	if err := decodeJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !updateHost(w, host, `UPDATE http SET quota_24h = ?, quota_28d = ? WHERE host = ?`, req.Quota24h, req.Quota28d, host) {
		return
	}

	clearHostCache(host)
	getHost(w, host)
}

func setHostActive(w http.ResponseWriter, host string, active bool) {
	if !updateHost(w, host, `UPDATE http SET active = ? WHERE host = ?`, active, host) {
		return
	}

	clearHostCache(host)
	getHost(w, host)
}

func getHostUsage(w http.ResponseWriter, host string) {
	var item usageResponse
	err := db.QueryRow(`SELECT hostId, host, in_total, out_total, in_24h, out_24h, in_28d, out_28d FROM http WHERE host = ?`, host).
		Scan(&item.HostID, &item.Host, &item.InTotal, &item.OutTotal, &item.In24h, &item.Out24h, &item.In28d, &item.Out28d)
	if err == sql.ErrNoRows {
		http.Error(w, "host not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "failed to get usage", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, item)
}

func updateHost(w http.ResponseWriter, host string, query string, args ...any) bool {
	result, err := db.Exec(query, args...)
	if err != nil {
		http.Error(w, "failed to update host", http.StatusInternalServerError)
		return false
	}

	affected, err := result.RowsAffected()
	if err != nil {
		http.Error(w, "failed to update host", http.StatusInternalServerError)
		return false
	}

	if affected == 0 {
		http.Error(w, "host not found", http.StatusNotFound)
		return false
	}

	return true
}

func clearHostCache(host string) {
	cacheMutex.Lock()
	delete(authCache, host)
	cacheMutex.Unlock()
}

func decodeJSON(r *http.Request, target any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("failed to write json response: %v", err)
	}
}

func startLogParser() {
	ticker := time.NewTicker(parseInterval)
	for range ticker.C {
		processLogs()
	}
}

func processLogs() {
	deltas := make(map[hostHourKey]logDelta)

	files, err := filepath.Glob(logPath + "*")
	if err != nil {
		log.Printf("Failed to discover traffic log files: %v", err)
		return
	}

	type trafficLogFile struct {
		Path    string
		Size    int64
		ModTime time.Time
	}

	trafficLogs := make([]trafficLogFile, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, filePath := range files {
		base := filepath.Base(filePath)
		if !strings.HasPrefix(base, filepath.Base(logPath)) {
			continue
		}
		if strings.HasSuffix(filePath, ".gz") {
			continue
		}
		if _, exists := seen[filePath]; exists {
			continue
		}

		info, statErr := os.Stat(filePath)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			log.Printf("Failed to stat traffic log %q: %v", filePath, statErr)
			continue
		}

		seen[filePath] = struct{}{}
		trafficLogs = append(trafficLogs, trafficLogFile{Path: filePath, Size: info.Size(), ModTime: info.ModTime()})
	}

	slices.SortFunc(trafficLogs, func(a, b trafficLogFile) int {
		return a.ModTime.Compare(b.ModTime)
	})

	priorLogStates := maps.Clone(logStates)
	baseLogName := filepath.Base(logPath)

	activeStates := make(map[string]struct{}, len(trafficLogs))
	for _, trafficLog := range trafficLogs {
		activeStates[trafficLog.Path] = struct{}{}

		lastState := logStates[trafficLog.Path]
		if lastState == (logReadState{}) {
			logFileBase := filepath.Base(trafficLog.Path)
			isRotatedLog := strings.HasPrefix(logFileBase, baseLogName+".")
			for statePath, state := range priorLogStates {
				if statePath == trafficLog.Path {
					continue
				}
				if !isRotatedLog {
					continue
				}
				if state.Size == trafficLog.Size && state.ModTime.Equal(trafficLog.ModTime) {
					lastState = state
					break
				}
			}
		}

		fromOffset, nextState, scanErr := collectTrafficLogDeltas(trafficLog.Path, lastState, deltas)
		if scanErr != nil {
			log.Printf("Failed to read traffic log %q from offset %d: %v", trafficLog.Path, fromOffset, scanErr)
			continue
		}

		logStates[trafficLog.Path] = nextState
	}

	for statePath := range logStates {
		if _, exists := activeStates[statePath]; exists {
			continue
		}
		delete(logStates, statePath)
	}

	if len(deltas) == 0 {
		return
	}

	tx, err := db.Begin()
	if err != nil {
		log.Printf("Ingestion engine failed to initiate tx segment: %v", err)
		return
	}

	nowTruncatedHour := time.Now().Truncate(time.Hour)
	window24hStart := nowTruncatedHour.Add(-23 * time.Hour).Format("2006-01-02 15:00:00")
	window28dStart := nowTruncatedHour.Add(-(27 * 24 * time.Hour)).Format("2006-01-02 15:00:00")
	hostIDs := make(map[string]int)
	updatedHosts := make(map[int]struct{})

	for key, delta := range deltas {
		hostID, found := hostIDs[key.Domain]
		if !found {
			err := tx.QueryRow("SELECT hostId FROM http WHERE host = ?", key.Domain).Scan(&hostID)
			if err == sql.ErrNoRows {
				res, _ := tx.Exec("INSERT INTO http (host, active) VALUES (?, 1)", key.Domain)
				id64, _ := res.LastInsertId()
				hostID = int(id64)
			}
			hostIDs[key.Domain] = hostID
		}
		updatedHosts[hostID] = struct{}{}

		_, _ = tx.Exec(`UPDATE http SET
			in_total = in_total + ?, out_total = out_total + ?
			WHERE hostId = ?`, delta.In, delta.Out, hostID)

		_, _ = tx.Exec(`INSERT INTO http_now (hostId, last_update, in_bytes, out_bytes)
			VALUES(?, ?, ?, ?)
			ON CONFLICT(hostId) DO UPDATE SET
			last_update = CASE WHEN excluded.last_update > last_update THEN excluded.last_update ELSE last_update END,
			in_bytes = in_bytes + ?, out_bytes = out_bytes + ?`,
			hostID, key.Hour, delta.In, delta.Out, delta.In, delta.Out)

		_, _ = tx.Exec(`INSERT INTO http_history (hostId, hour, in_bytes, out_bytes)
			VALUES(?, ?, ?, ?)
			ON CONFLICT(hostId, hour) DO UPDATE SET
			in_bytes = in_bytes + ?, out_bytes = out_bytes + ?`,
			hostID, key.Hour, delta.In, delta.Out, delta.In, delta.Out)
	}

	for hostID := range updatedHosts {
		var in24h, out24h, in28d, out28d int64
		_ = tx.QueryRow(`SELECT COALESCE(SUM(in_bytes), 0), COALESCE(SUM(out_bytes), 0)
			FROM http_history WHERE hostId = ? AND hour >= ?`, hostID, window24hStart).Scan(&in24h, &out24h)
		_ = tx.QueryRow(`SELECT COALESCE(SUM(in_bytes), 0), COALESCE(SUM(out_bytes), 0)
			FROM http_history WHERE hostId = ? AND hour >= ?`, hostID, window28dStart).Scan(&in28d, &out28d)

		_, _ = tx.Exec(`UPDATE http SET
			in_24h = ?, out_24h = ?,
			in_28d = ?, out_28d = ?
			WHERE hostId = ?`, in24h, out24h, in28d, out28d, hostID)
	}

	if err := tx.Commit(); err == nil {
		log.Println("Ingestion parsing iteration executed completely.")
	} else {
		tx.Rollback()
		log.Printf("Transaction processing issue detected. Ingestion rolled back: %v", err)
	}
}

func collectTrafficLogDeltas(logFilePath string, lastState logReadState, deltas map[hostHourKey]logDelta) (int64, logReadState, error) {
	file, err := os.Open(logFilePath)
	if err != nil {
		return 0, logReadState{}, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return 0, logReadState{}, err
	}

	startOffset := int64(0)
	if lastState.Size <= info.Size() {
		startOffset = lastState.Size
	}

	if startOffset > 0 {
		if _, err := file.Seek(startOffset, io.SeekStart); err != nil {
			return startOffset, logReadState{}, err
		}
	}

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		parts := strings.Split(scanner.Text(), "\t")
		if len(parts) < 4 {
			continue
		}

		domain := parts[1]
		if domain == "" || domain == "-" {
			continue
		}

		ts, tsErr := time.Parse(time.RFC3339, parts[0])
		if tsErr != nil {
			continue
		}
		hour := ts.Truncate(time.Hour).UTC().Format("2006-01-02 15:00:00")

		inField := parts[2]
		if inField == "-" {
			inField = "0"
		}

		outField := parts[3]
		if outField == "-" {
			outField = "0"
		}

		inBytes, inErr := strconv.ParseInt(inField, 10, 64)
		outBytes, outErr := strconv.ParseInt(outField, 10, 64)
		if inErr != nil || outErr != nil {
			continue
		}

		key := hostHourKey{Domain: domain, Hour: hour}
		delta := deltas[key]
		delta.In += inBytes
		delta.Out += outBytes
		deltas[key] = delta
	}

	if err := scanner.Err(); err != nil {
		return startOffset, logReadState{}, err
	}

	return startOffset, logReadState{Size: info.Size(), ModTime: info.ModTime()}, nil
}
