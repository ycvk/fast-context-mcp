package search

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ToolExecutor struct {
	root string

	mu                  sync.Mutex
	collectedRGPatterns []string
	collectedFiles      map[string]*fileAccumulator
	collectedFileOrder  []string

	resultMaxLines int
	lineMaxChars   int
	rgPath         string
}

type fileAccumulator struct {
	Path     string
	FullPath string
	Ranges   [][2]int
}

func NewToolExecutor(projectRoot string) *ToolExecutor {
	return &ToolExecutor{
		root:           filepath.Clean(projectRoot),
		collectedFiles: make(map[string]*fileAccumulator),
		resultMaxLines: readIntEnv("FC_RESULT_MAX_LINES", 50, 1, 500),
		lineMaxChars:   readIntEnv("FC_LINE_MAX_CHARS", 250, 20, 10000),
		rgPath:         resolveRGPath(),
	}
}

func (e *ToolExecutor) CollectedPatterns() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.collectedRGPatterns))
	copy(out, e.collectedRGPatterns)
	return out
}

func (e *ToolExecutor) addPattern(p string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.collectedRGPatterns = append(e.collectedRGPatterns, p)
}

func (e *ToolExecutor) addFileRange(path string, start, end int) {
	cleanedPath := cleanPathToken(path)
	rel, fullPath, ok := safeFilePathFromCodebasePath(cleanedPath, e.root)
	if !ok {
		return
	}
	if start <= 0 {
		start = 1
	}
	if end < start {
		end = start
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	acc, exists := e.collectedFiles[fullPath]
	if !exists {
		acc = &fileAccumulator{Path: rel, FullPath: fullPath}
		e.collectedFiles[fullPath] = acc
		e.collectedFileOrder = append(e.collectedFileOrder, fullPath)
	}
	acc.Ranges = append(acc.Ranges, [2]int{start, end})
}

func (e *ToolExecutor) collectFromRGOutput(text string) {
	for _, m := range rgOutputPathLineRe.FindAllStringSubmatch(text, -1) {
		line, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		e.addFileRange(m[1], line, line)
	}
}

func (e *ToolExecutor) CollectedFiles(maxResults int) []FileMatch {
	e.mu.Lock()
	defer e.mu.Unlock()

	if len(e.collectedFileOrder) == 0 {
		return nil
	}

	out := make([]FileMatch, 0, len(e.collectedFileOrder))
	for _, key := range e.collectedFileOrder {
		acc := e.collectedFiles[key]
		if acc == nil {
			continue
		}
		out = append(out, FileMatch{
			Path:     acc.Path,
			FullPath: acc.FullPath,
			Ranges:   mergeRanges(acc.Ranges),
		})
		if maxResults > 0 && len(out) >= maxResults {
			break
		}
	}
	return out
}

func (e *ToolExecutor) realPath(virtual string) string {
	if strings.HasPrefix(virtual, "/codebase") {
		rel := strings.TrimLeft(strings.TrimPrefix(virtual, "/codebase"), "/")
		return filepath.Join(e.root, rel)
	}
	return virtual
}

func (e *ToolExecutor) remap(text string) string {
	normalizedRoot := filepath.ToSlash(e.root)
	normalizedText := strings.ReplaceAll(text, e.root, "/codebase")
	normalizedText = strings.ReplaceAll(normalizedText, normalizedRoot, "/codebase")
	return normalizedText
}

func (e *ToolExecutor) truncate(text string) string {
	lines := strings.Split(text, "\n")
	limit := len(lines)
	if limit > e.resultMaxLines {
		limit = e.resultMaxLines
	}
	out := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		line := lines[i]
		runes := []rune(line)
		if len(runes) > e.lineMaxChars {
			line = string(runes[:e.lineMaxChars])
		}
		out = append(out, line)
	}
	if len(lines) > e.resultMaxLines {
		out = append(out, "... (lines truncated) ...")
	}
	return strings.Join(out, "\n")
}

func (e *ToolExecutor) rg(ctx context.Context, pattern, path string, include, exclude []string) string {
	e.addPattern(pattern)
	rp := e.realPath(path)
	st, err := os.Stat(rp)
	if err != nil || st == nil {
		return fmt.Sprintf("Error: path does not exist: %s", path)
	}

	if e.rgPath == "" {
		return "Error: ripgrep binary not found"
	}

	args := []string{"--no-heading", "-n", "--max-count", "50", pattern, rp}
	for _, g := range include {
		args = append(args, "--glob", g)
	}
	for _, g := range exclude {
		args = append(args, "--glob", "!"+g)
	}

	subCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(subCtx, e.rgPath, args...)
	cmd.Env = append(os.Environ(), "RIPGREP_CONFIG_PATH=")
	out, err := cmd.CombinedOutput()
	if err == nil {
		text := string(out)
		if text == "" {
			text = "(no matches)"
		}
		remapped := e.remap(text)
		e.collectFromRGOutput(remapped)
		return e.truncate(remapped)
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "(no matches)"
	}

	if len(out) > 0 {
		return e.truncate(e.remap(string(out)))
	}
	return fmt.Sprintf("Error: %v", err)
}

func (e *ToolExecutor) readFile(ctx context.Context, file string, startLine, endLine *int) string {
	rp := e.realPath(file)
	st, err := os.Stat(rp)
	if err != nil || st == nil || st.IsDir() {
		return fmt.Sprintf("Error: file not found: %s", file)
	}

	f, err := os.Open(rp)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	defer f.Close()

	start := 1
	if startLine != nil && *startLine > 0 {
		start = *startLine
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNum := 0
	out := make([]string, 0, 128)
	for scanner.Scan() {
		lineNum++
		if lineNum < start {
			continue
		}
		if endLine != nil && *endLine > 0 && lineNum > *endLine {
			break
		}
		out = append(out, fmt.Sprintf("%d:%s", lineNum, scanner.Text()))
	}
	if len(out) == 0 {
		return ""
	}
	end := lineNum
	if endLine != nil && *endLine > 0 && *endLine < end {
		end = *endLine
	}
	e.addFileRange(file, start, end)
	return e.truncate(strings.Join(out, "\n"))
}

func (e *ToolExecutor) tree(ctx context.Context, path string, levels *int) string {
	rp := e.realPath(path)
	st, err := os.Stat(rp)
	if err != nil || st == nil || !st.IsDir() {
		return fmt.Sprintf("Error: dir not found: %s", path)
	}

	maxDepth := 0
	if levels != nil && *levels > 0 {
		maxDepth = *levels
	}
	treeText, err := renderTree(rp, maxDepth, false)
	if err != nil {
		return fmt.Sprintf("Error: failed to generate tree for %s", path)
	}

	lines := strings.Split(treeText, "\n")
	dirName := filepath.Base(rp)
	if len(lines) > 0 && lines[0] == dirName {
		lines[0] = path
		treeText = strings.Join(lines, "\n")
	}

	return e.truncate(e.remap(treeText))
}

func (e *ToolExecutor) ls(ctx context.Context, path string, longFormat, allFiles bool) string {
	rp := e.realPath(path)
	st, err := os.Stat(rp)
	if err != nil || st == nil || !st.IsDir() {
		return fmt.Sprintf("Error: dir not found: %s", path)
	}

	entries, err := os.ReadDir(rp)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !allFiles && strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	if !longFormat {
		return e.truncate(strings.Join(names, "\n"))
	}

	lines := []string{fmt.Sprintf("total %d", len(names))}
	for _, name := range names {
		fp := filepath.Join(rp, name)
		info, err := os.Stat(fp)
		if err != nil {
			lines = append(lines, fmt.Sprintf("?---------  ? ?     ?        ? ? ?     ? %s", name))
			continue
		}
		typeChar := "-"
		if info.IsDir() {
			typeChar = "d"
		}
		size := fmt.Sprintf("%8d", info.Size())
		mtime := info.ModTime()
		dateStr := mtime.Format("Jan 02 15:04")
		lines = append(lines, fmt.Sprintf("%srwxr-xr-x  1 user  staff %s %s %s", typeChar, size, dateStr, name))
	}
	return e.truncate(e.remap(strings.Join(lines, "\n")))
}

func (e *ToolExecutor) glob(ctx context.Context, pattern, path, typeFilter string) string {
	rp := e.realPath(path)
	matches := make([]string, 0, 100)

	// Pre-compile glob regex once for the entire walk.
	rx, compileErr := compileGlob(pattern)
	if compileErr != nil {
		return fmt.Sprintf("Error: invalid glob pattern: %v", compileErr)
	}

	walk := func(current string, recursive bool) {
		_ = filepath.WalkDir(current, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if len(matches) >= 100 {
				return filepath.SkipDir
			}
			if p == current {
				return nil
			}
			rel, err := filepath.Rel(current, p)
			if err != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)

			if !recursive {
				if strings.Contains(rel, "/") {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}

			if rx.MatchString(rel) || rx.MatchString(filepath.Base(p)) {
				if typeFilter == "file" && d.IsDir() {
					return nil
				}
				if typeFilter == "directory" && !d.IsDir() {
					return nil
				}
				matches = append(matches, p)
			}

			if d.IsDir() && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		})
	}

	walk(rp, strings.Contains(pattern, "**"))

	sort.Strings(matches)
	if len(matches) > 100 {
		matches = matches[:100]
	}
	remapped := make([]string, 0, len(matches))
	for _, m := range matches {
		remapped = append(remapped, e.remap(m))
	}
	out := strings.Join(remapped, "\n")
	if out == "" {
		return "(no matches)"
	}
	return out
}

func (e *ToolExecutor) execCommand(ctx context.Context, cmd map[string]any) string {
	t, _ := cmd["type"].(string)
	switch t {
	case "rg":
		return e.rg(ctx,
			asString(cmd["pattern"]),
			asString(cmd["path"]),
			asStringSlice(cmd["include"]),
			asStringSlice(cmd["exclude"]),
		)
	case "readfile":
		return e.readFile(ctx,
			asString(cmd["file"]),
			asOptionalInt(cmd["start_line"]),
			asOptionalInt(cmd["end_line"]),
		)
	case "tree":
		return e.tree(ctx, asString(cmd["path"]), asOptionalInt(cmd["levels"]))
	case "ls":
		return e.ls(ctx, asString(cmd["path"]), asBool(cmd["long_format"]), asBool(cmd["all"]))
	case "glob":
		tf := asString(cmd["type_filter"])
		if tf == "" {
			tf = "all"
		}
		return e.glob(ctx, asString(cmd["pattern"]), asString(cmd["path"]), tf)
	default:
		return fmt.Sprintf("Error: unknown command type '%s'", t)
	}
}

func (e *ToolExecutor) ExecToolCall(ctx context.Context, args map[string]any) string {
	keys := sortedCommandKeys(args)
	type result struct {
		key    string
		output string
	}
	results := make([]result, len(keys))
	var wg sync.WaitGroup
	wg.Add(len(keys))
	for i, key := range keys {
		go func() {
			defer wg.Done()
			obj, _ := args[key].(map[string]any)
			results[i] = result{
				key:    key,
				output: e.execCommand(ctx, obj),
			}
		}()
	}
	wg.Wait()

	parts := make([]string, 0, len(results))
	for _, item := range results {
		parts = append(parts, fmt.Sprintf("<%s_result>\n%s\n</%s_result>", item.key, item.output, item.key))
	}
	return strings.Join(parts, "")
}

func sortedCommandKeys(args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for k := range args {
		if strings.HasPrefix(k, "command") {
			if _, ok := args[k].(map[string]any); ok {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

func readIntEnv(name string, defaultValue, min, max int) int {
	raw := os.Getenv(name)
	value, err := strconv.Atoi(raw)
	if err != nil {
		return defaultValue
	}
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

var rgPathOnce sync.Once
var cachedRGPath string
var rgOutputPathLineRe = regexp.MustCompile(`(?m)^(/codebase[^:\n]+):(\d+):`)

func resolveRGPath() string {
	rgPathOnce.Do(func() {
		if p := os.Getenv("FC_RG_PATH"); p != "" {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				cachedRGPath = p
				return
			}
		}

		if p, err := exec.LookPath("rg"); err == nil {
			cachedRGPath = p
		}
	})
	return cachedRGPath
}

// compileGlob compiles a glob pattern into a *regexp.Regexp for reuse.
func compileGlob(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				b.WriteString(".*")
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
				}
			} else {
				b.WriteString(`[^/]*`)
			}
		case '?':
			b.WriteString(`[^/]`)
		case '[':
			end := strings.IndexByte(pattern[i:], ']')
			if end == -1 {
				b.WriteString(`\[`)
			} else {
				b.WriteString(pattern[i : i+end+1])
				i += end
			}
		default:
			if strings.ContainsRune(`.+^${}()|\`, rune(c)) {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func mergeRanges(ranges [][2]int) [][2]int {
	if len(ranges) == 0 {
		return nil
	}

	sorted := make([][2]int, len(ranges))
	copy(sorted, ranges)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i][0] == sorted[j][0] {
			return sorted[i][1] < sorted[j][1]
		}
		return sorted[i][0] < sorted[j][0]
	})

	merged := make([][2]int, 0, len(sorted))
	current := sorted[0]
	for i := 1; i < len(sorted); i++ {
		next := sorted[i]
		if next[0] <= current[1]+1 {
			if next[1] > current[1] {
				current[1] = next[1]
			}
			continue
		}
		merged = append(merged, current)
		current = next
	}
	merged = append(merged, current)
	return merged
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asOptionalInt(v any) *int {
	switch n := v.(type) {
	case float64:
		i := int(n)
		return &i
	case int:
		i := n
		return &i
	default:
		return nil
	}
}

func asStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		if arr2, ok2 := v.([]string); ok2 {
			return arr2
		}
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, it := range arr {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
