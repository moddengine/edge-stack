package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func setupLogParserTestDB(t *testing.T) {
	t.Helper()

	tmpDB := filepath.Join(t.TempDir(), "quota-parser.db")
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
	logStates = make(map[string]logReadState)

	initSchema()
}

func sumTrafficForHost(t *testing.T, host string) (int64, int64) {
	t.Helper()

	var inTotal, outTotal int64
	err := db.QueryRow(`SELECT in_total, out_total FROM http WHERE host = ?`, host).Scan(&inTotal, &outTotal)
	if err != nil {
		t.Fatalf("failed to fetch traffic totals for %s: %v", host, err)
	}

	return inTotal, outTotal
}

func TestProcessLogs_ParsesTimestampFirstFormat(t *testing.T) {
	setupLogParserTestDB(t)

	tmpDir := t.TempDir()

	logFile := filepath.Join(tmpDir, "traffic.tsv")
	if err := os.WriteFile(logFile, []byte("2026-05-19T20:00:00Z\texample.test\t100\t300\n"), 0o644); err != nil {
		t.Fatalf("failed to write traffic log: %v", err)
	}

	setLogPathForTest(t, logFile)

	processLogs()

	inTotal, outTotal := sumTrafficForHost(t, "example.test")
	if inTotal != 100 || outTotal != 300 {
		t.Fatalf("expected in/out totals 100/300, got %d/%d", inTotal, outTotal)
	}
}

func TestProcessLogs_TreatsDashByteFieldsAsZero(t *testing.T) {
	setupLogParserTestDB(t)

	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "traffic.tsv")
	if err := os.WriteFile(logFile, []byte("2026-05-19T20:00:00Z\tdash.example.test\t-\t250\n2026-05-19T20:01:00Z\tdash.example.test\t100\t-\n"), 0o644); err != nil {
		t.Fatalf("failed to write traffic log: %v", err)
	}

	setLogPathForTest(t, logFile)

	processLogs()

	inTotal, outTotal := sumTrafficForHost(t, "dash.example.test")
	if inTotal != 100 || outTotal != 250 {
		t.Fatalf("expected in/out totals 100/250, got %d/%d", inTotal, outTotal)
	}
}

func TestProcessLogs_UpdatesHistoryHourAndRollups(t *testing.T) {
	setupLogParserTestDB(t)
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "traffic.tsv")
	setLogPathForTest(t, logFile)

	logTS := time.Now().UTC().Truncate(time.Hour)

	if err := os.WriteFile(logFile, []byte(fmt.Sprintf("%s\thourly.example.test\t100\t300\n", logTS.Format(time.RFC3339))), 0o644); err != nil {
		t.Fatalf("failed to write traffic log: %v", err)
	}

	processLogs()

	var hostID int
	err := db.QueryRow(`SELECT hostId FROM http WHERE host = ?`, "hourly.example.test").Scan(&hostID)
	if err != nil {
		t.Fatalf("failed to fetch host id: %v", err)
	}

	var inTotal, outTotal, in24h, out24h, in28d, out28d int64
	err = db.QueryRow(`SELECT in_total, out_total, in_24h, out_24h, in_28d, out_28d FROM http WHERE hostId = ?`, hostID).
		Scan(&inTotal, &outTotal, &in24h, &out24h, &in28d, &out28d)
	if err != nil {
		t.Fatalf("failed to fetch rolled up counters: %v", err)
	}

	if inTotal != 100 || outTotal != 300 || in24h != 100 || out24h != 300 || in28d != 100 || out28d != 300 {
		t.Fatalf("expected totals/rollups 100/300, got total=%d/%d 24h=%d/%d 28d=%d/%d", inTotal, outTotal, in24h, out24h, in28d, out28d)
	}

	var hour string
	var inBytes, outBytes int64
	err = db.QueryRow(`SELECT hour, in_bytes, out_bytes FROM http_history WHERE hostId = ?`, hostID).
		Scan(&hour, &inBytes, &outBytes)
	if err != nil {
		t.Fatalf("failed to fetch history row: %v", err)
	}

	wantHour := logTS.Format("2006-01-02 15:00:00")
	if hour != wantHour {
		t.Fatalf("expected history hour %q, got %q", wantHour, hour)
	}
	if inBytes != 100 || outBytes != 300 {
		t.Fatalf("expected hourly bytes 100/300, got %d/%d", inBytes, outBytes)
	}
}

func TestProcessLogs_RollupWindowsExcludeOutdatedHistory(t *testing.T) {
	setupLogParserTestDB(t)
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "traffic.tsv")
	setLogPathForTest(t, logFile)

	nowHour := time.Now().Truncate(time.Hour)

	result, err := db.Exec(`INSERT INTO http (host, active) VALUES (?, 1)`, "window.example.test")
	if err != nil {
		t.Fatalf("failed to seed host row: %v", err)
	}

	hostID64, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("failed to get seeded host id: %v", err)
	}
	hostID := int(hostID64)

	seedHistory := func(ts time.Time, inBytes int64, outBytes int64) {
		t.Helper()
		_, execErr := db.Exec(
			`INSERT INTO http_history (hostId, hour, in_bytes, out_bytes) VALUES (?, ?, ?, ?)`,
			hostID,
			ts.Format("2006-01-02 15:00:00"),
			inBytes,
			outBytes,
		)
		if execErr != nil {
			t.Fatalf("failed to seed history row: %v", execErr)
		}
	}

	seedHistory(nowHour.Add(-1*time.Hour), 10, 20)            // in 24h + 28d
	seedHistory(nowHour.Add(-23*time.Hour), 30, 40)           // in 24h + 28d
	seedHistory(nowHour.Add(-25*time.Hour), 50, 60)           // out of 24h, in 28d
	seedHistory(nowHour.Add(-(27 * 24 * time.Hour)), 70, 80)  // in 28d
	seedHistory(nowHour.Add(-(29 * 24 * time.Hour)), 90, 100) // out of 28d

	if err := os.WriteFile(logFile, []byte(fmt.Sprintf("%s\twindow.example.test\t1\t2\n", nowHour.UTC().Format(time.RFC3339))), 0o644); err != nil {
		t.Fatalf("failed to write traffic log: %v", err)
	}

	processLogs()

	var in24h, out24h, in28d, out28d int64
	err = db.QueryRow(`SELECT in_24h, out_24h, in_28d, out_28d FROM http WHERE hostId = ?`, hostID).
		Scan(&in24h, &out24h, &in28d, &out28d)
	if err != nil {
		t.Fatalf("failed to fetch recomputed rollups: %v", err)
	}

	if in24h != 41 || out24h != 62 {
		t.Fatalf("expected 24h rollup 41/62, got %d/%d", in24h, out24h)
	}

	if in28d != 161 || out28d != 202 {
		t.Fatalf("expected 28d rollup 161/202, got %d/%d", in28d, out28d)
	}
}

func TestProcessLogs_ReadsRotatedAndCurrentWithoutDoubleCounting(t *testing.T) {
	setupLogParserTestDB(t)
	tmpDir := t.TempDir()
	setLogPathForTest(t, filepath.Join(tmpDir, "traffic.tsv"))

	rotated := filepath.Join(tmpDir, "traffic.tsv.1")
	current := filepath.Join(tmpDir, "traffic.tsv")

	if err := os.WriteFile(rotated, []byte("2026-05-19T20:00:00Z\texample.test\t10\t20\n"), 0o644); err != nil {
		t.Fatalf("failed to write rotated log: %v", err)
	}
	if err := os.WriteFile(current, []byte("2026-05-19T20:05:00Z\texample.test\t30\t40\n"), 0o644); err != nil {
		t.Fatalf("failed to write current log: %v", err)
	}

	processLogs()

	inTotal, outTotal := sumTrafficForHost(t, "example.test")
	if inTotal != 40 || outTotal != 60 {
		t.Fatalf("expected in/out totals 40/60 after first pass, got %d/%d", inTotal, outTotal)
	}

	processLogs()
	inTotal, outTotal = sumTrafficForHost(t, "example.test")
	if inTotal != 40 || outTotal != 60 {
		t.Fatalf("expected in/out totals to remain 40/60 after second pass, got %d/%d", inTotal, outTotal)
	}

	if err := os.WriteFile(current, []byte("2026-05-19T20:05:00Z\texample.test\t30\t40\n2026-05-19T20:10:00Z\texample.test\t1\t2\n"), 0o644); err != nil {
		t.Fatalf("failed to append current log: %v", err)
	}

	processLogs()
	inTotal, outTotal = sumTrafficForHost(t, "example.test")
	if inTotal != 41 || outTotal != 62 {
		t.Fatalf("expected in/out totals 41/62 after appending, got %d/%d", inTotal, outTotal)
	}
}

func TestProcessLogs_ResumesAcrossRotationWithoutRecountingOldTraffic(t *testing.T) {
	setupLogParserTestDB(t)
	tmpDir := t.TempDir()
	setLogPathForTest(t, filepath.Join(tmpDir, "traffic.tsv"))

	rotated := filepath.Join(tmpDir, "traffic.tsv.1")
	current := filepath.Join(tmpDir, "traffic.tsv")

	if err := os.WriteFile(current, []byte("2026-05-19T20:00:00Z\trotate.example.test\t10\t20\n"), 0o644); err != nil {
		t.Fatalf("failed to write initial current log: %v", err)
	}

	processLogs()
	inTotal, outTotal := sumTrafficForHost(t, "rotate.example.test")
	if inTotal != 10 || outTotal != 20 {
		t.Fatalf("expected in/out totals 10/20 after first pass, got %d/%d", inTotal, outTotal)
	}

	if err := os.Rename(current, rotated); err != nil {
		t.Fatalf("failed to rotate traffic log: %v", err)
	}
	if err := os.WriteFile(current, []byte("2026-05-19T20:05:00Z\trotate.example.test\t1\t2\n"), 0o644); err != nil {
		t.Fatalf("failed to write new current log: %v", err)
	}

	processLogs()
	inTotal, outTotal = sumTrafficForHost(t, "rotate.example.test")
	if inTotal != 11 || outTotal != 22 {
		t.Fatalf("expected in/out totals 11/22 after rotation, got %d/%d", inTotal, outTotal)
	}

	processLogs()
	inTotal, outTotal = sumTrafficForHost(t, "rotate.example.test")
	if inTotal != 11 || outTotal != 22 {
		t.Fatalf("expected in/out totals to remain 11/22 on re-read, got %d/%d", inTotal, outTotal)
	}
}

func setLogPathForTest(t *testing.T, path string) {
	t.Helper()

	old := logPath
	logPath = path
	t.Cleanup(func() {
		logPath = old
	})
}
