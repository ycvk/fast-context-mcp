package search

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fast-context-mcp/go/internal/windsurf"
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

type protocolConfig struct {
	AppVersion       string
	AppVersionSource string
	LSVersion        string
	Locale           string
	Model            string
}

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

type HTTPStatusError struct {
	Status int
	Body   string
}

func (e *HTTPStatusError) Error() string {
	if body := compactErrorBody(e.Body); body != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, body)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func SearchWithContent(opts SearchOptions) (string, error) {
	result, err := Search(opts)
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

func Search(opts SearchOptions) (*SearchResult, error) {
	projectRoot := filepath.Clean(opts.ProjectRoot)
	if projectRoot == "" {
		projectRoot = "."
	}
	maxTurns := clampInt(opts.MaxTurns, 1, 5, 3)
	maxCommands := clampInt(opts.MaxCommands, 1, 20, 8)
	maxResults := clampInt(opts.MaxResults, 1, 30, 10)
	treeDepth := clampInt(opts.TreeDepth, 1, 6, 3)
	timeoutMS := clampInt(opts.TimeoutMS, 1000, 300000, 30000)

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
		token, err := getCachedJWT(apiKey, protocol)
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

	okRate, err := checkRateLimit(apiKey, jwt, protocol)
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
		respData, err := streamingRequest(proto, timeoutMS, 2, protocol)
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
			results := executor.ExecToolCall(toolArgs)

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

type chatMessage struct {
	Role         int
	Content      string
	ToolCallID   string
	ToolName     string
	ToolArgsJSON string
	RefCallID    string
}

func buildRequest(apiKey, jwt string, messages []chatMessage, toolDefs string, protocol protocolConfig) []byte {
	req := &ProtobufEncoder{}
	req.WriteMessage(1, buildMetadata(apiKey, jwt, protocol))
	for _, m := range messages {
		msg := &ProtobufEncoder{}
		msg.WriteVarint(2, uint64(m.Role))
		msg.WriteString(3, m.Content)
		if m.ToolCallID != "" && m.ToolName != "" && m.ToolArgsJSON != "" {
			tc := &ProtobufEncoder{}
			tc.WriteString(1, m.ToolCallID)
			tc.WriteString(2, m.ToolName)
			tc.WriteString(3, m.ToolArgsJSON)
			msg.WriteMessage(6, tc)
		}
		if m.RefCallID != "" {
			msg.WriteString(7, m.RefCallID)
		}
		req.WriteMessage(2, msg)
	}
	req.WriteString(3, toolDefs)
	return req.Bytes()
}

func buildMetadata(apiKey, jwt string, protocol protocolConfig) *ProtobufEncoder {
	meta := &ProtobufEncoder{}
	meta.WriteString(1, wsApp)
	meta.WriteString(2, protocol.AppVersion)
	meta.WriteString(3, apiKey)
	meta.WriteString(4, protocol.Locale)

	host, _ := os.Hostname()
	nodePlatform := mapNodePlatform(runtime.GOOS)
	nodeArch := mapNodeArch(runtime.GOARCH)
	release, version, machine := systemReleaseVersionMachine()
	if machine == "" {
		machine = nodeArch
	}
	sysInfo := map[string]any{
		"Os":             nodePlatform,
		"Arch":           nodeArch,
		"Release":        release,
		"Version":        version,
		"Machine":        machine,
		"Nodename":       host,
		"Sysname":        mapOSName(nodePlatform),
		"ProductVersion": "",
	}
	sysBytes, _ := json.Marshal(sysInfo)
	meta.WriteString(5, string(sysBytes))
	meta.WriteString(7, protocol.LSVersion)

	modelName := detectCPUModel()
	totalMemory := detectTotalMemory()
	cpuInfo := map[string]any{
		"NumSockets": 1,
		"NumCores":   runtime.NumCPU(),
		"NumThreads": runtime.NumCPU(),
		"VendorID":   "",
		"Family":     "0",
		"Model":      "0",
		"ModelName":  modelName,
		"Memory":     totalMemory,
	}
	cpuBytes, _ := json.Marshal(cpuInfo)
	meta.WriteString(8, string(cpuBytes))
	meta.WriteString(12, wsApp)
	meta.WriteString(21, jwt)
	meta.WriteBytes(30, []byte{0x00, 0x01})
	return meta
}

func buildSystemPrompt(maxTurns, maxCommands, maxResults int) string {
	tpl := `You are an expert software engineer, responsible for providing context to another engineer.
Use restricted_exec tool only.
You can use commands: rg, readfile, tree, ls, glob.
Do not use more than {max_commands} commands in a single turn.
You have at most {max_turns} turns.
Return final answer as:
<ANSWER><file path="/codebase/..."><range>start-end</range></file></ANSWER>
Return at most {max_results} files.`
	return strings.NewReplacer(
		"{max_turns}", strconv.Itoa(maxTurns),
		"{max_commands}", strconv.Itoa(maxCommands),
		"{max_results}", strconv.Itoa(maxResults),
	).Replace(tpl)
}

func buildToolDefinitions(maxCommands int) (string, error) {
	props := map[string]any{}
	for i := 1; i <= maxCommands; i++ {
		props[fmt.Sprintf("command%d", i)] = map[string]any{
			"type":        "object",
			"description": fmt.Sprintf("Command %d to execute.", i),
			"oneOf": []any{
				map[string]any{
					"properties": map[string]any{
						"type":    map[string]any{"type": "string", "const": "rg"},
						"pattern": map[string]any{"type": "string"},
						"path":    map[string]any{"type": "string"},
						"include": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"exclude": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					},
					"required": []string{"type", "pattern", "path"},
				},
				map[string]any{
					"properties": map[string]any{
						"type":       map[string]any{"type": "string", "const": "readfile"},
						"file":       map[string]any{"type": "string"},
						"start_line": map[string]any{"type": "integer"},
						"end_line":   map[string]any{"type": "integer"},
					},
					"required": []string{"type", "file"},
				},
				map[string]any{
					"properties": map[string]any{
						"type":   map[string]any{"type": "string", "const": "tree"},
						"path":   map[string]any{"type": "string"},
						"levels": map[string]any{"type": "integer"},
					},
					"required": []string{"type", "path"},
				},
				map[string]any{
					"properties": map[string]any{
						"type":        map[string]any{"type": "string", "const": "ls"},
						"path":        map[string]any{"type": "string"},
						"long_format": map[string]any{"type": "boolean"},
						"all":         map[string]any{"type": "boolean"},
					},
					"required": []string{"type", "path"},
				},
				map[string]any{
					"properties": map[string]any{
						"type":        map[string]any{"type": "string", "const": "glob"},
						"pattern":     map[string]any{"type": "string"},
						"path":        map[string]any{"type": "string"},
						"type_filter": map[string]any{"type": "string", "enum": []string{"file", "directory", "all"}},
					},
					"required": []string{"type", "pattern", "path"},
				},
			},
		}
	}

	tools := []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "restricted_exec",
				"description": "Execute restricted commands in parallel.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": props,
					"required":   []string{"command1"},
				},
			},
		},
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "answer",
				"description": "Final answer with relevant files and line ranges.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"answer": map[string]any{"type": "string"},
					},
					"required": []string{"answer"},
				},
			},
		},
	}
	b, err := json.Marshal(tools)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func parseResponse(data []byte) (thinking, toolName string, toolArgs map[string]any, hasTool bool) {
	frames := connectFrameDecode(data)
	allText := ""

	for _, frame := range frames {
		textCandidate := stripInvalidUTF8(frame)
		if strings.HasPrefix(textCandidate, "{") {
			var errObj struct {
				Error *struct {
					Code    any    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(textCandidate), &errObj); err == nil && errObj.Error != nil {
				return fmt.Sprintf("[Error] %v: %s", errObj.Error.Code, errObj.Error.Message), "", nil, false
			}
		}

		rawText := stripInvalidUTF8(frame)
		if strings.Contains(rawText, "[TOOL_CALLS]") {
			allText = rawText
			break
		}
		for _, s := range extractStrings(frame) {
			if len(s) > 10 {
				allText += s
			}
		}
	}

	thinking, toolName, toolArgs, ok := parseToolCall(allText)
	if ok {
		return thinking, toolName, toolArgs, true
	}
	return allText, "", nil, false
}

func parseToolCall(text string) (thinking, name string, args map[string]any, ok bool) {
	text = strings.ReplaceAll(text, "</s>", "")
	re := regexp.MustCompile(`(?s)\[TOOL_CALLS\](\w+)(?:\[ARGS\])?\s*(\{.+)`)
	m := re.FindStringSubmatchIndex(text)
	if m == nil {
		return "", "", nil, false
	}

	name = text[m[2]:m[3]]
	raw := strings.TrimSpace(text[m[4]:m[5]])
	end := findJSONObjectEnd(raw)
	if end <= 0 {
		end = len(raw)
	}

	var parsed map[string]any
	sanitized := sanitizeToolArgsJSON(raw[:end])
	if err := json.Unmarshal([]byte(sanitized), &parsed); err != nil {
		parsed = parseToolArgsByCommand(sanitized)
		if len(parsed) == 0 {
			return "", "", nil, false
		}
	}
	parsed = normalizeToolArgs(parsed)
	thinking = strings.TrimSpace(text[:m[0]])
	return thinking, name, parsed, true
}

func sanitizeToolArgsJSON(raw string) string {
	return commandTypeFixupRe.ReplaceAllString(raw, `{"type":"$1",`)
}

func normalizeToolArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for key, value := range args {
		cmd, ok := value.(map[string]any)
		if !ok {
			out[key] = value
			continue
		}

		cmd = unwrapNestedCommand(cmd)
		inferMissingCommandType(cmd)
		out[key] = cmd
	}
	return out
}

func parseToolArgsByCommand(raw string) map[string]any {
	parsed := make(map[string]any)
	for _, m := range commandKeyRe.FindAllStringSubmatchIndex(raw, -1) {
		key := raw[m[2]:m[3]]

		searchFrom := m[1]
		openOffset := strings.IndexByte(raw[searchFrom:], '{')
		if openOffset < 0 {
			continue
		}
		objStart := searchFrom + openOffset
		objEnd := findJSONObjectEnd(raw[objStart:])
		if objEnd <= 0 {
			continue
		}
		objRaw := sanitizeToolArgsJSON(raw[objStart : objStart+objEnd])

		var cmd map[string]any
		if err := json.Unmarshal([]byte(objRaw), &cmd); err != nil {
			continue
		}
		parsed[key] = cmd
	}
	return parsed
}

func unwrapNestedCommand(cmd map[string]any) map[string]any {
	for _, name := range []string{"rg", "readfile", "tree", "ls", "glob"} {
		nested, ok := cmd[name].(map[string]any)
		if !ok {
			continue
		}
		if _, hasType := nested["type"]; !hasType {
			nested["type"] = name
		}
		return nested
	}
	return cmd
}

func inferMissingCommandType(cmd map[string]any) {
	if t, ok := cmd["type"].(string); ok && strings.TrimSpace(t) != "" {
		return
	}

	if _, hasFile := cmd["file"]; hasFile {
		cmd["type"] = "readfile"
		return
	}

	_, hasPattern := cmd["pattern"]
	_, hasPath := cmd["path"]
	if hasPattern && hasPath {
		if _, hasTypeFilter := cmd["type_filter"]; hasTypeFilter {
			cmd["type"] = "glob"
			return
		}
		cmd["type"] = "rg"
		return
	}

	if _, hasLevels := cmd["levels"]; hasLevels && hasPath {
		cmd["type"] = "tree"
		return
	}
	if _, hasLong := cmd["long_format"]; hasLong && hasPath {
		cmd["type"] = "ls"
		return
	}
	if _, hasAll := cmd["all"]; hasAll && hasPath {
		cmd["type"] = "ls"
	}
}

func findJSONObjectEnd(s string) int {
	depth := 0
	inString := false
	escaped := false
	for i, r := range s {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				inString = false
			}
			continue
		}
		switch r {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

var (
	answerXMLFileRe      = regexp.MustCompile(`(?s)<file\s+path=['"]([^'"]+)['"]>(.*?)</file>`)
	answerRangeRe        = regexp.MustCompile(`<range>(\d+)-(\d+)</range>`)
	answerCodebasePathRe = regexp.MustCompile("/codebase[^\\s\"'`<>]*")
	answerCodebaseHeadRe = regexp.MustCompile(`^/codebase[/\\]?`)
	commandTypeFixupRe   = regexp.MustCompile(`\{"(rg|readfile|tree|ls|glob)",`)
	commandKeyRe         = regexp.MustCompile(`"(command\d+)"\s*:`)
)

func parseAnswer(text, projectRoot string) *SearchResult {
	root := filepath.Clean(projectRoot)
	files := parseAnswerXMLFiles(text, root)
	if len(files) == 0 {
		// Upstream may return natural language text instead of strict XML.
		files = parseAnswerTextFiles(text, root)
	}
	return &SearchResult{Files: files}
}

func parseAnswerXMLFiles(text, projectRoot string) []FileMatch {
	files := make([]FileMatch, 0, 8)
	for _, m := range answerXMLFileRe.FindAllStringSubmatch(text, -1) {
		rel, fullPath, ok := safeFilePathFromCodebasePath(m[1], projectRoot)
		if !ok {
			continue
		}

		ranges := make([][2]int, 0, 4)
		for _, rm := range answerRangeRe.FindAllStringSubmatch(m[2], -1) {
			start, _ := strconv.Atoi(rm[1])
			end, _ := strconv.Atoi(rm[2])
			ranges = append(ranges, [2]int{start, end})
		}
		files = append(files, FileMatch{
			Path:     rel,
			FullPath: fullPath,
			Ranges:   ranges,
		})
	}
	return files
}

func parseAnswerTextFiles(text, projectRoot string) []FileMatch {
	matches := answerCodebasePathRe.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}

	files := make([]FileMatch, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	for _, rawPath := range matches {
		cleaned := cleanPathToken(rawPath)
		if cleaned == "" {
			continue
		}
		rel, fullPath, ok := safeFilePathFromCodebasePath(cleaned, projectRoot)
		if !ok {
			continue
		}
		if _, exists := seen[fullPath]; exists {
			continue
		}
		seen[fullPath] = struct{}{}
		files = append(files, FileMatch{
			Path:     rel,
			FullPath: fullPath,
		})
	}
	return files
}

func cleanPathToken(token string) string {
	cleaned := strings.TrimSpace(token)
	cleaned = strings.Trim(cleaned, "`\"'()[]{}<>")
	cleaned = strings.TrimRight(cleaned, ".,;:!?")
	return cleaned
}

func safeFilePathFromCodebasePath(codebasePath, projectRoot string) (rel string, fullPath string, ok bool) {
	rel = answerCodebaseHeadRe.ReplaceAllString(codebasePath, "")
	rel = strings.TrimLeft(rel, "/\\")
	if rel == "" {
		return "", "", false
	}

	fullPath = filepath.Clean(filepath.Join(projectRoot, rel))
	relToRoot, err := filepath.Rel(projectRoot, fullPath)
	if err != nil {
		return "", "", false
	}
	if relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return "", "", false
	}
	return rel, fullPath, true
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

var jwtCache sync.Map

type jwtEntry struct {
	Token     string
	ExpiresAt int64
}

func getCachedJWT(apiKey string, protocol protocolConfig) (string, error) {
	cacheKey := apiKey + "|" + protocol.AppVersion + "|" + protocol.LSVersion
	now := time.Now().Unix()
	if val, ok := jwtCache.Load(cacheKey); ok {
		entry := val.(jwtEntry)
		if entry.ExpiresAt > now+60 {
			return entry.Token, nil
		}
	}
	token, err := fetchJWT(apiKey, protocol)
	if err != nil {
		return "", err
	}
	exp := jwtExp(token)
	if exp == 0 {
		exp = now + 3600
	}
	jwtCache.Store(cacheKey, jwtEntry{Token: token, ExpiresAt: exp})
	return token, nil
}

func fetchJWT(apiKey string, protocol protocolConfig) (string, error) {
	meta := &ProtobufEncoder{}
	meta.WriteString(1, wsApp)
	meta.WriteString(2, protocol.AppVersion)
	meta.WriteString(3, apiKey)
	meta.WriteString(4, protocol.Locale)
	meta.WriteString(7, protocol.LSVersion)
	meta.WriteString(12, wsApp)
	meta.WriteBytes(30, []byte{0x00, 0x01})

	outer := &ProtobufEncoder{}
	outer.WriteMessage(1, meta)

	resp, err := unaryRequest(authBase+"/GetUserJwt", outer.Bytes(), false)
	if err != nil {
		return "", fmt.Errorf("GetUserJwt failed: %w", err)
	}
	for _, s := range extractStrings(resp) {
		if strings.HasPrefix(s, "eyJ") && strings.Contains(s, ".") {
			return s, nil
		}
	}
	return "", fmt.Errorf("failed to extract JWT from GetUserJwt response")
}

func checkRateLimit(apiKey, jwt string, protocol protocolConfig) (bool, error) {
	req := &ProtobufEncoder{}
	req.WriteMessage(1, buildMetadata(apiKey, jwt, protocol))
	req.WriteString(3, protocol.Model)
	_, err := unaryRequest(apiBase+"/CheckUserMessageRateLimit", req.Bytes(), true)
	if err == nil {
		return true, nil
	}
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) && statusErr.Status == 429 {
		return false, nil
	}
	// Keep behavior consistent with Node: do not block on transient network issues.
	return true, fmt.Errorf("CheckUserMessageRateLimit failed: %w", err)
}

var (
	tlsFallbackMu      sync.Mutex
	tlsFallbackApplied bool
)

func applyTLSFallbackIfAllowed() bool {
	tlsFallbackMu.Lock()
	defer tlsFallbackMu.Unlock()
	if tlsFallbackApplied {
		return true
	}
	if os.Getenv("NODE_TLS_REJECT_UNAUTHORIZED") != "" {
		return false
	}
	tlsFallbackApplied = true
	return true
}

func unaryRequest(url string, protoBytes []byte, compress bool) ([]byte, error) {
	headers := map[string]string{
		"Content-Type":             "application/proto",
		"Connect-Protocol-Version": "1",
		"User-Agent":               "connect-go/1.18.1 (go1.25.5)",
		"Accept-Encoding":          "gzip",
	}

	body := protoBytes
	if compress {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		if _, err := gz.Write(protoBytes); err != nil {
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
		body = b.Bytes()
		headers["Content-Encoding"] = "gzip"
	}

	do := func(client *http.Client) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &HTTPStatusError{Status: resp.StatusCode, Body: string(data)}
		}
		if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
			reader, err := gzip.NewReader(bytes.NewReader(data))
			if err == nil {
				unzipped, readErr := io.ReadAll(reader)
				_ = reader.Close()
				if readErr == nil {
					data = unzipped
				}
			}
		}
		return data, nil
	}

	client := &http.Client{}
	data, err := do(client)
	if err == nil {
		return data, nil
	}
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) {
		return nil, err
	}

	if applyTLSFallbackIfAllowed() {
		insecureClient := &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
			},
		}
		return do(insecureClient)
	}
	return nil, err
}

func streamingRequest(protoBytes []byte, timeoutMS, maxRetries int, protocol protocolConfig) ([]byte, error) {
	frame, err := connectFrameEncode(protoBytes, true)
	if err != nil {
		return nil, err
	}
	traceID := strings.ReplaceAll(uuid.NewString(), "-", "")
	spanID := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	abortMS := timeoutMS + 5000

	headers := map[string]string{
		"Content-Type":             "application/connect+proto",
		"Connect-Protocol-Version": "1",
		"Connect-Accept-Encoding":  "gzip",
		"Connect-Content-Encoding": "gzip",
		"Connect-Timeout-Ms":       strconv.Itoa(timeoutMS),
		"User-Agent":               "connect-go/1.18.1 (go1.25.5)",
		"Accept-Encoding":          "identity",
		"Baggage": "sentry-release=language-server-windsurf@" + protocol.LSVersion +
			",sentry-environment=stable,sentry-sampled=false,sentry-trace_id=" + traceID +
			",sentry-public_key=b813f73488da69eedec534dba1029111",
		"Sentry-Trace": traceID + "-" + spanID + "-0",
	}

	do := func(client *http.Client) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(abortMS)*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/GetDevstralStream", bytes.NewReader(frame))
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &HTTPStatusError{Status: resp.StatusCode, Body: string(data)}
		}
		return data, nil
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		client := &http.Client{}
		data, err := do(client)
		if err == nil {
			return data, nil
		}
		lastErr = err

		var statusErr *HTTPStatusError
		if errors.As(err, &statusErr) {
			if statusErr.Status >= 400 && statusErr.Status < 500 && statusErr.Status != 429 {
				return nil, err
			}
		}

		if attempt == 0 && applyTLSFallbackIfAllowed() {
			insecureClient := &http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
				},
			}
			data, err2 := do(insecureClient)
			if err2 == nil {
				return data, nil
			}
			lastErr = err2
			if errors.As(err2, &statusErr) {
				if statusErr.Status >= 400 && statusErr.Status < 500 && statusErr.Status != 429 {
					return nil, err2
				}
			}
		}

		if attempt < maxRetries {
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
	}
	return nil, lastErr
}

func jwtExp(jwt string) int64 {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return 0
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return 0
	}
	exp, ok := payload["exp"].(float64)
	if !ok {
		return 0
	}
	return int64(exp)
}

func resolveProtocolConfig() protocolConfig {
	appVersion := strings.TrimSpace(os.Getenv("WS_APP_VER"))
	appVersionSource := "env:WS_APP_VER"
	if appVersion == "" {
		version, dbPath, err := windsurf.ExtractAppVersion("")
		if err == nil && version != "" {
			appVersion = version
			appVersionSource = "state.vscdb:" + dbPath
		} else {
			appVersion = defaultAppV
			appVersionSource = "default"
			if err != nil {
				debugf("auto-detect WS_APP_VER failed: %v", err)
			}
		}
	}

	return protocolConfig{
		AppVersion:       appVersion,
		AppVersionSource: appVersionSource,
		LSVersion:        envOr("WS_LS_VER", defaultLSV),
		Locale:           envOr("WS_LOCALE", "zh-cn"),
		Model:            envOr("WS_MODEL", defaultModel),
	}
}

func statusFromError(err error) int {
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) {
		return statusErr.Status
	}
	return 0
}

func compactErrorBody(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	body = strings.ReplaceAll(body, "\r", " ")
	body = strings.ReplaceAll(body, "\n", " ")
	body = strings.Join(strings.Fields(body), " ")
	if len(body) > 220 {
		return body[:220] + "..."
	}
	return body
}

func debugEnabled() bool {
	v := strings.TrimSpace(os.Getenv("FC_DEBUG"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func debugf(format string, args ...any) {
	if !debugEnabled() {
		return
	}
	_, _ = fmt.Fprintf(os.Stderr, "[fast-context-go] "+format+"\n", args...)
}

func mapNodePlatform(goos string) string {
	switch goos {
	case "windows":
		return "win32"
	default:
		return goos
	}
}

func mapNodeArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x64"
	default:
		return goarch
	}
}

func systemReleaseVersionMachine() (release string, version string, machine string) {
	release = runtime.GOOS
	version = runtime.Version()
	machine = mapNodeArch(runtime.GOARCH)

	if out, err := exec.Command("uname", "-r").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			release = v
		}
	}
	if out, err := exec.Command("uname", "-v").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			version = v
		}
	}
	if out, err := exec.Command("uname", "-m").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			machine = v
		}
	}
	return release, version, machine
}

func detectCPUModel() string {
	switch runtime.GOOS {
	case "darwin":
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" {
				return s
			}
		}
	case "linux":
		file, err := os.Open("/proc/cpuinfo")
		if err == nil {
			defer file.Close()
			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				line := scanner.Text()
				if strings.HasPrefix(line, "model name") {
					if parts := strings.SplitN(line, ":", 2); len(parts) == 2 {
						if s := strings.TrimSpace(parts[1]); s != "" {
							return s
						}
					}
				}
			}
		}
	case "windows":
		if v := strings.TrimSpace(os.Getenv("PROCESSOR_IDENTIFIER")); v != "" {
			return v
		}
	}
	return "Unknown"
}

func detectTotalMemory() uint64 {
	switch runtime.GOOS {
	case "darwin":
		if out, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
			if n, parseErr := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64); parseErr == nil {
				return n
			}
		}
	case "linux":
		file, err := os.Open("/proc/meminfo")
		if err == nil {
			defer file.Close()
			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if strings.HasPrefix(line, "MemTotal:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if n, parseErr := strconv.ParseUint(fields[1], 10, 64); parseErr == nil {
							return n * 1024
						}
					}
				}
			}
		}
	}
	return 0
}

func mapOSName(nodePlatform string) string {
	switch nodePlatform {
	case "darwin":
		return "Darwin"
	case "win32":
		return "Windows_NT"
	default:
		return "Linux"
	}
}

func envOr(key, defaultValue string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return defaultValue
	}
	return v
}

func clampInt(value, minValue, maxValue, fallback int) int {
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
