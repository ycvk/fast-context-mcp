package windsurf

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type KeyInfo struct {
	APIKey string
	DBPath string
	Error  string
	Hint   string
}

func ExtractKey(dbPath string) KeyInfo {
	resolvedPath, pathErr := resolveDBPath(dbPath)
	if pathErr != nil {
		return KeyInfo{
			Error:  pathErr.Error(),
			DBPath: "",
		}
	}
	dbPath = resolvedPath

	if st, err := os.Stat(dbPath); err != nil || st.IsDir() {
		return KeyInfo{
			Error:  fmt.Sprintf("Windsurf database not found: %s", dbPath),
			Hint:   "Ensure Windsurf is installed and logged in.",
			DBPath: dbPath,
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return KeyInfo{
			Error:  fmt.Sprintf("Failed to read database: %v", err),
			DBPath: dbPath,
		}
	}
	defer db.Close()

	var rawValue string
	err = db.QueryRow("SELECT value FROM ItemTable WHERE key = 'windsurfAuthStatus'").Scan(&rawValue)
	if err == sql.ErrNoRows {
		return KeyInfo{
			Error:  "windsurfAuthStatus record not found",
			Hint:   "Ensure Windsurf is logged in.",
			DBPath: dbPath,
		}
	}
	if err != nil {
		return KeyInfo{
			Error:  fmt.Sprintf("Failed to read database: %v", err),
			DBPath: dbPath,
		}
	}

	var payload struct {
		APIKey string `json:"apiKey"`
	}
	if err := json.Unmarshal([]byte(rawValue), &payload); err != nil {
		return KeyInfo{
			Error:  "windsurfAuthStatus data parse failed",
			DBPath: dbPath,
		}
	}
	if payload.APIKey == "" {
		return KeyInfo{
			Error:  "apiKey field is empty",
			DBPath: dbPath,
		}
	}

	return KeyInfo{
		APIKey: payload.APIKey,
		DBPath: dbPath,
	}
}

// ExtractAppVersion reads the local Windsurf app version from state.vscdb.
// It tries windsurfChangelog/lastVersion first, then dismissedVersion.
func ExtractAppVersion(dbPath string) (version string, resolvedPath string, err error) {
	resolvedPath, err = resolveDBPath(dbPath)
	if err != nil {
		return "", "", err
	}
	if st, statErr := os.Stat(resolvedPath); statErr != nil || st.IsDir() {
		return "", resolvedPath, fmt.Errorf("Windsurf database not found: %s", resolvedPath)
	}

	db, err := sql.Open("sqlite", resolvedPath)
	if err != nil {
		return "", resolvedPath, fmt.Errorf("failed to read database: %w", err)
	}
	defer db.Close()

	candidates := []string{
		"windsurfChangelog/lastVersion",
		"windsurfChangelog/dismissedVersion",
	}
	for _, key := range candidates {
		var value string
		queryErr := db.QueryRow("SELECT value FROM ItemTable WHERE key = ?", key).Scan(&value)
		if queryErr == sql.ErrNoRows {
			continue
		}
		if queryErr != nil {
			return "", resolvedPath, fmt.Errorf("failed to read database: %w", queryErr)
		}
		value = strings.TrimSpace(value)
		if value != "" {
			return value, resolvedPath, nil
		}
	}
	return "", resolvedPath, fmt.Errorf("windsurf version not found")
}

func DefaultDBPath() (string, error) {
	candidates, err := candidateDBPaths()
	if err != nil {
		return "", err
	}
	if selected, ok := pickMostRecentExistingPath(candidates); ok {
		return selected, nil
	}
	// Keep legacy fallback path when no candidate exists yet.
	return candidates[len(candidates)-1], nil
}

func candidateDBPaths() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("cannot determine home directory: %w", err)
	}

	switch runtime.GOOS {
	case "darwin":
		base := filepath.Join(home, "Library", "Application Support")
		return []string{
			filepath.Join(base, "Windsurf - Next", "User", "globalStorage", "state.vscdb"),
			filepath.Join(base, "Windsurf", "User", "globalStorage", "state.vscdb"),
		}, nil
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			return nil, fmt.Errorf("cannot determine APPDATA path")
		}
		return []string{
			filepath.Join(appData, "Windsurf - Next", "User", "globalStorage", "state.vscdb"),
			filepath.Join(appData, "Windsurf", "User", "globalStorage", "state.vscdb"),
		}, nil
	default:
		config := os.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(home, ".config")
		}
		return []string{
			filepath.Join(config, "Windsurf - Next", "User", "globalStorage", "state.vscdb"),
			filepath.Join(config, "Windsurf", "User", "globalStorage", "state.vscdb"),
		}, nil
	}
}

func resolveDBPath(dbPath string) (string, error) {
	if dbPath != "" {
		return dbPath, nil
	}
	return DefaultDBPath()
}

func pickMostRecentExistingPath(candidates []string) (string, bool) {
	type pathWithTime struct {
		path string
		t    time.Time
	}
	found := make([]pathWithTime, 0, len(candidates))
	for _, p := range candidates {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		found = append(found, pathWithTime{path: p, t: st.ModTime()})
	}
	if len(found) == 0 {
		return "", false
	}
	slices.SortFunc(found, func(a, b pathWithTime) int {
		if a.t.After(b.t) {
			return -1
		}
		if a.t.Before(b.t) {
			return 1
		}
		return 0
	})
	return found[0].path, true
}

func FormatExtractKeyOutput(info KeyInfo) string {
	if info.Error != "" {
		return fmt.Sprintf("Error: %s\n%s\nDB path: %s", info.Error, info.Hint, fallbackDBPath(info.DBPath))
	}

	key := info.APIKey
	prefixLen := minInt(30, len(key))
	suffixLen := minInt(10, len(key))
	masked := fmt.Sprintf("%s...%s", key[:prefixLen], key[len(key)-suffixLen:])

	return "Windsurf API Key extracted successfully\n\n" +
		fmt.Sprintf("  Key: %s\n", masked) +
		fmt.Sprintf("  Length: %d\n", len(key)) +
		fmt.Sprintf("  Source: %s\n\n", info.DBPath) +
		"Usage:\n" +
		fmt.Sprintf("  export WINDSURF_API_KEY=\"%s\"", key)
}

func fallbackDBPath(path string) string {
	if path == "" {
		return "N/A"
	}
	return path
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
