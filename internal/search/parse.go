package search

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	answerXMLFileRe      = regexp.MustCompile(`(?s)<file\s+path=['"]([^'"]+)['"]>(.*?)</file>`)
	answerRangeRe        = regexp.MustCompile(`<range>(\d+)-(\d+)</range>`)
	answerCodebasePathRe = regexp.MustCompile("/codebase[^\\s\"'`<>]*")
	answerCodebaseHeadRe = regexp.MustCompile(`^/codebase[/\\]?`)
	commandTypeFixupRe   = regexp.MustCompile(`\{"(rg|readfile|tree|ls|glob)",`)
	commandKeyRe         = regexp.MustCompile(`"(command\d+)"\s*:`)
	toolCallRe           = regexp.MustCompile(`(?s)\[TOOL_CALLS\](\w+)(?:\[ARGS\])?\s*(\{.+)`)
)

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
	re := toolCallRe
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
