package search

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
)

const (
	apiBase      = "https://server.self-serve.windsurf.com/exa.api_server_pb.ApiServerService"
	authBase     = "https://server.self-serve.windsurf.com/exa.auth_pb.AuthService"
	wsApp        = "windsurf"
	defaultAppV  = "1.48.2"
	defaultLSV   = "1.9544.35"
	defaultModel = "MODEL_SWE_1_6_FAST"
)

type SearchOptions struct {
	Query       string
	ProjectRoot string
	APIKey      string
	JWT         string
	MaxTurns    int
	MaxCommands int
	MaxResults  int
	TreeDepth   int
	TimeoutMS   int
}

type SearchResult struct {
	Files       []FileMatch `json:"files"`
	RawResponse string      `json:"raw_response,omitempty"`
	Error       string      `json:"error,omitempty"`
	HTTPStatus  int         `json:"httpStatus,omitempty"`
	RGPatterns  []string    `json:"rg_patterns,omitempty"`
	Meta        *SearchMeta `json:"_meta,omitempty"`
}

type FileMatch struct {
	Path     string   `json:"path"`
	FullPath string   `json:"full_path"`
	Ranges   [][2]int `json:"ranges"`
}

type SearchMeta struct {
	TreeDepth  int     `json:"treeDepth"`
	TreeSizeKB float64 `json:"treeSizeKB"`
	FellBack   bool    `json:"fellBack"`
}

func SearchWithContent(ctx context.Context, opts SearchOptions) (string, error) {
	result, err := Search(ctx, opts)
	if err != nil {
		return "", err
	}

	if result.Error != "" {
		errMsg := fmt.Sprintf("Error: %s", result.Error)
		status := result.HTTPStatus
		meta := result.Meta
		switch status {
		case 403:
			errMsg += "\n\n[hint] 403 Forbidden: Authentication failed. The API key may be expired or revoked. " +
				"Try re-extracting with extract_windsurf_key, re-login in Windsurf, or set a fresh WINDSURF_API_KEY." +
				"\n[hint] If your local Windsurf version changed, set WS_APP_VER/WS_LS_VER explicitly." +
				"\n[hint] If you already have a valid JWT, set WINDSURF_JWT to bypass GetUserJwt."
			if strings.Contains(strings.ToLower(result.Error), "subscription is not active") {
				errMsg += "\n[hint] Upstream reports subscription inactive. Renew/activate your Windsurf plan before retrying."
			}
		case 401:
			errMsg += "\n\n[hint] 401 Unauthorized: Invalid API key or JWT. Re-extract the key or set WINDSURF_API_KEY."
		case 429:
			errMsg += "\n\n[hint] 429 Rate limited: Too many requests. Wait a moment and retry."
		default:
			if (status == 413 || status >= 400) && meta != nil {
				errMsg += fmt.Sprintf("\n\n[diagnostic] tree_depth_used=%d, tree_size=%.1fKB", meta.TreeDepth, meta.TreeSizeKB)
				if meta.FellBack {
					errMsg += " (auto fell back from requested depth)"
				}
				errMsg += fmt.Sprintf("\n[config] max_turns=%d, max_results=%d, max_commands=%d, timeout_ms=%d",
					opts.MaxTurns, opts.MaxResults, opts.MaxCommands, opts.TimeoutMS)
				errMsg += "\n[hint] If the error is payload-related, try a lower tree_depth value."
			}
		}
		return errMsg, nil
	}

	files := result.Files
	uniquePatterns := uniqueFiltered(result.RGPatterns, 3)
	if len(files) == 0 && len(uniquePatterns) == 0 {
		if result.RawResponse != "" {
			return "No relevant files found.\n\nRaw response:\n" + result.RawResponse, nil
		}
		return "No relevant files found.", nil
	}

	parts := make([]string, 0, len(files)+8)
	if len(files) > 0 {
		parts = append(parts, fmt.Sprintf("Found %d relevant files.", len(files)))
		parts = append(parts, "")
		for i, f := range files {
			rangeParts := make([]string, 0, len(f.Ranges))
			for _, r := range f.Ranges {
				rangeParts = append(rangeParts, fmt.Sprintf("L%d-%d", r[0], r[1]))
			}
			line := fmt.Sprintf("  [%d/%d] %s", i+1, len(files), f.FullPath)
			if len(rangeParts) > 0 {
				line += " (" + strings.Join(rangeParts, ", ") + ")"
			}
			parts = append(parts, line)
		}
	} else {
		parts = append(parts, "No files found.")
	}
	if len(uniquePatterns) > 0 {
		parts = append(parts, "")
		parts = append(parts, "grep keywords: "+strings.Join(uniquePatterns, ", "))
	}
	if result.Meta != nil {
		parts = append(parts, "")
		fb := ""
		if result.Meta.FellBack {
			fb = " (fell back from requested depth)"
		}
		parts = append(parts, fmt.Sprintf("[config] tree_depth=%d%s, tree_size=%.1fKB, max_turns=%d, max_results=%d, timeout_ms=%d",
			result.Meta.TreeDepth, fb, result.Meta.TreeSizeKB, opts.MaxTurns, opts.MaxResults, opts.TimeoutMS))
	}
	return strings.Join(parts, "\n"), nil
}

func Search(ctx context.Context, opts SearchOptions) (*SearchResult, error) {
	projectRoot := filepath.Clean(opts.ProjectRoot)
	if projectRoot == "" {
		projectRoot = "."
	}
	maxTurns := ClampInt(opts.MaxTurns, 1, 5, 3)
	maxCommands := ClampInt(opts.MaxCommands, 1, 20, 8)
	maxResults := ClampInt(opts.MaxResults, 1, 30, 10)
	treeDepth := ClampInt(opts.TreeDepth, 1, 6, 3)
	timeoutMS := ClampInt(opts.TimeoutMS, 1000, 300000, 30000)

	apiKey := strings.TrimSpace(opts.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("WINDSURF_API_KEY"))
	}
	if apiKey == "" {
		return &SearchResult{Files: nil, Error: "Windsurf API Key not found. Set WINDSURF_API_KEY."}, nil
	}

	protocol := resolveProtocolConfig()
	debugf("protocol: app=%s(source=%s) ls=%s model=%s locale=%s",
		protocol.AppVersion, protocol.AppVersionSource, protocol.LSVersion, protocol.Model, protocol.Locale)

	jwt := opts.JWT
	jwtSource := "argument"
	if jwt == "" {
		jwt = strings.TrimSpace(os.Getenv("WINDSURF_JWT"))
		if jwt != "" {
			jwtSource = "env:WINDSURF_JWT"
		}
	}
	if jwt == "" {
		jwtSource = "GetUserJwt"
		token, err := getCachedJWT(ctx, apiKey, protocol)
		if err != nil {
			return &SearchResult{
				Files:      nil,
				Error:      err.Error(),
				HTTPStatus: statusFromError(err),
			}, nil
		}
		jwt = token
	}

	debugf("jwt source: %s", jwtSource)

	okRate, err := checkRateLimit(ctx, apiKey, jwt, protocol)
	if err == nil && !okRate {
		return &SearchResult{Files: nil, Error: "Rate limited, please try again later"}, nil
	}
	if err != nil {
		return &SearchResult{
			Files:      nil,
			Error:      err.Error(),
			HTTPStatus: statusFromError(err),
		}, nil
	}

	executor := NewToolExecutor(projectRoot)
	toolDefs, err := buildToolDefinitions(maxCommands)
	if err != nil {
		return nil, err
	}
	systemPrompt := buildSystemPrompt(maxTurns, maxCommands, maxResults)

	repoMap, actualDepth, sizeBytes, fellBack := getRepoMap(projectRoot, treeDepth)
	userContent := fmt.Sprintf("Problem Statement: %s\n\nRepo Map (tree -L %d /codebase):\n```text\n%s\n```", opts.Query, actualDepth, repoMap)

	messages := []chatMessage{
		{Role: 5, Content: systemPrompt},
		{Role: 1, Content: userContent},
	}

	totalCalls := maxTurns + 1
	for turn := 0; turn < totalCalls; turn++ {
		proto := buildRequest(apiKey, jwt, messages, toolDefs, protocol)
		respData, err := streamingRequest(ctx, proto, timeoutMS, 2, protocol)
		if err != nil {
			return &SearchResult{
				Files:      nil,
				Error:      fmt.Sprintf("Request failed: %s", err.Error()),
				HTTPStatus: statusFromError(err),
			}, nil
		}

		thinking, toolName, toolArgs, hasTool := parseResponse(respData)
		if !hasTool {
			if strings.HasPrefix(thinking, "[Error]") {
				return &SearchResult{Files: nil, Error: thinking}, nil
			}
			return &SearchResult{Files: nil, RawResponse: thinking}, nil
		}

		switch toolName {
		case "answer":
			answerXML := asString(toolArgs["answer"])
			result := parseAnswer(answerXML, projectRoot)
			if len(result.Files) == 0 {
				result.Files = executor.CollectedFiles(maxResults)
			}
			result.RGPatterns = uniqueStrings(executor.CollectedPatterns())
			result.Meta = &SearchMeta{
				TreeDepth:  actualDepth,
				TreeSizeKB: round1(float64(sizeBytes) / 1024),
				FellBack:   fellBack,
			}
			return result, nil
		case "restricted_exec":
			callID := uuid.NewString()
			argsJSON, _ := json.Marshal(toolArgs)
			results := executor.ExecToolCall(ctx, toolArgs)

			messages = append(messages,
				chatMessage{
					Role:         2,
					Content:      thinking,
					ToolCallID:   callID,
					ToolName:     "restricted_exec",
					ToolArgsJSON: string(argsJSON),
				},
				chatMessage{
					Role:      4,
					Content:   results,
					RefCallID: callID,
				},
			)

			if turn >= maxTurns-1 {
				messages = append(messages, chatMessage{
					Role:    1,
					Content: "You have no turns left. Now you MUST provide your final ANSWER, even if it's not complete.",
				})
			}
		default:
			return &SearchResult{Files: nil, Error: "unknown tool from model: " + toolName}, nil
		}
	}

	return &SearchResult{
		Files:      nil,
		Error:      "Max turns reached without getting an answer",
		RGPatterns: uniqueStrings(executor.CollectedPatterns()),
		Meta: &SearchMeta{
			TreeDepth:  actualDepth,
			TreeSizeKB: round1(float64(sizeBytes) / 1024),
			FellBack:   fellBack,
		},
	}, nil
}

func getRepoMap(projectRoot string, targetDepth int) (tree string, depth int, sizeBytes int, fellBack bool) {
	const maxTreeBytes = 250 * 1024
	dirName := filepath.Base(projectRoot)
	for l := targetDepth; l >= 1; l-- {
		out, err := renderTree(projectRoot, l, false)
		if err != nil {
			continue
		}
		lines := strings.Split(out, "\n")
		if len(lines) > 0 && lines[0] == dirName {
			lines[0] = "/codebase"
			out = strings.Join(lines, "\n")
		}
		out = strings.ReplaceAll(out, filepath.Clean(projectRoot), "/codebase")
		size := len([]byte(out))
		if size <= maxTreeBytes {
			return out, l, size, l < targetDepth
		}
	}

	entries, err := os.ReadDir(projectRoot)
	if err != nil {
		tree = "/codebase\n(empty or inaccessible)"
		return tree, 0, len(tree), true
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	lines := []string{"/codebase"}
	for _, name := range names {
		lines = append(lines, "├── "+name)
	}
	tree = strings.Join(lines, "\n")
	return tree, 0, len([]byte(tree)), true
}

// --- Shared utility functions ---

var debugEnabled = sync.OnceValue(func() bool {
	v := strings.TrimSpace(os.Getenv("FC_DEBUG"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
})

var searchLogger = sync.OnceValue(func() *slog.Logger {
	level := slog.LevelInfo
	if debugEnabled() {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
	}))
})

func debugf(format string, args ...any) {
	searchLogger().DebugContext(context.Background(), fmt.Sprintf(format, args...))
}

func envOr(key, defaultValue string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return defaultValue
	}
	return v
}

func ClampInt(value, minValue, maxValue, fallback int) int {
	if value == 0 {
		value = fallback
	}
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, v := range values {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func uniqueFiltered(values []string, minLen int) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, v := range values {
		if len(v) < minLen {
			continue
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
