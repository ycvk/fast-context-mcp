package windsurf

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestExtractKeySuccess(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db := mustOpenSQLite(t, dbPath)
	defer db.Close()

	_, err := db.Exec("CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)")
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	_, err = db.Exec(
		"INSERT INTO ItemTable(key, value) VALUES(?, ?)",
		"windsurfAuthStatus",
		`{"apiKey":"sk-ws-01-abcdefghijklmnopqrstuvwxyz"}`,
	)
	if err != nil {
		t.Fatalf("insert row: %v", err)
	}

	info := ExtractKey(dbPath)
	if info.Error != "" {
		t.Fatalf("unexpected error: %s", info.Error)
	}
	if info.APIKey != "sk-ws-01-abcdefghijklmnopqrstuvwxyz" {
		t.Fatalf("unexpected api key: %s", info.APIKey)
	}
	if info.DBPath != dbPath {
		t.Fatalf("unexpected db path: %s", info.DBPath)
	}
}

func TestExtractKeyNoRow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db := mustOpenSQLite(t, dbPath)
	defer db.Close()

	_, err := db.Exec("CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)")
	if err != nil {
		t.Fatalf("create table: %v", err)
	}

	info := ExtractKey(dbPath)
	if info.Error == "" {
		t.Fatalf("expected error for missing windsurfAuthStatus row")
	}
}

func TestFormatExtractKeyOutputError(t *testing.T) {
	output := FormatExtractKeyOutput(KeyInfo{
		Error:  "boom",
		Hint:   "check login",
		DBPath: "/tmp/db",
	})
	if output == "" {
		t.Fatalf("expected non-empty output")
	}
	if want := "Error: boom"; !strings.HasPrefix(output, want) {
		t.Fatalf("unexpected output prefix: %s", output)
	}
}

func TestExtractAppVersionSuccess(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db := mustOpenSQLite(t, dbPath)
	defer db.Close()

	_, err := db.Exec("CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)")
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	_, err = db.Exec(
		"INSERT INTO ItemTable(key, value) VALUES(?, ?)",
		"windsurfChangelog/lastVersion",
		"1.12.36",
	)
	if err != nil {
		t.Fatalf("insert row: %v", err)
	}

	version, resolvedPath, err := ExtractAppVersion(dbPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if version != "1.12.36" {
		t.Fatalf("unexpected version: %s", version)
	}
	if resolvedPath != dbPath {
		t.Fatalf("unexpected db path: %s", resolvedPath)
	}
}

func TestExtractAppVersionFallsBackToDismissedVersion(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db := mustOpenSQLite(t, dbPath)
	defer db.Close()

	_, err := db.Exec("CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)")
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	_, err = db.Exec(
		"INSERT INTO ItemTable(key, value) VALUES(?, ?)",
		"windsurfChangelog/dismissedVersion",
		"1.11.0",
	)
	if err != nil {
		t.Fatalf("insert row: %v", err)
	}

	version, _, err := ExtractAppVersion(dbPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if version != "1.11.0" {
		t.Fatalf("unexpected version: %s", version)
	}
}

func TestPickMostRecentExistingPath(t *testing.T) {
	dir := t.TempDir()
	older := filepath.Join(dir, "older.vscdb")
	newer := filepath.Join(dir, "newer.vscdb")
	if err := os.WriteFile(older, []byte("x"), 0o600); err != nil {
		t.Fatalf("write older file: %v", err)
	}
	if err := os.WriteFile(newer, []byte("x"), 0o600); err != nil {
		t.Fatalf("write newer file: %v", err)
	}

	now := time.Now()
	if err := os.Chtimes(older, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("set older time: %v", err)
	}
	if err := os.Chtimes(newer, now, now); err != nil {
		t.Fatalf("set newer time: %v", err)
	}

	got, ok := pickMostRecentExistingPath([]string{older, newer})
	if !ok {
		t.Fatalf("expected existing candidate")
	}
	if got != newer {
		t.Fatalf("expected %s, got %s", newer, got)
	}
}

func TestPickMostRecentExistingPathNoFile(t *testing.T) {
	_, ok := pickMostRecentExistingPath([]string{"/tmp/non-existent-1", "/tmp/non-existent-2"})
	if ok {
		t.Fatalf("expected no existing candidate")
	}
}

func mustOpenSQLite(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	return db
}
