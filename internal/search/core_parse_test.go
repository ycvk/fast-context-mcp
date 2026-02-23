package search

import (
	"path/filepath"
	"testing"
)

func TestParseToolCallWithArgsTag(t *testing.T) {
	text := `Some thinking
[TOOL_CALLS]restricted_exec[ARGS]{"command1":{"type":"rg","pattern":"x","path":"/codebase"}}`

	thinking, name, args, ok := parseToolCall(text)
	if !ok {
		t.Fatalf("expected parse success")
	}
	if name != "restricted_exec" {
		t.Fatalf("unexpected tool name: %s", name)
	}
	if thinking != "Some thinking" {
		t.Fatalf("unexpected thinking: %q", thinking)
	}
	if _, exists := args["command1"]; !exists {
		t.Fatalf("expected command1 in args")
	}
}

func TestParseToolCallWithoutArgsTag(t *testing.T) {
	text := `Thought
[TOOL_CALLS]restricted_exec {"command1":{"type":"rg","pattern":"x","path":"/codebase"}}`

	_, name, args, ok := parseToolCall(text)
	if !ok {
		t.Fatalf("expected parse success")
	}
	if name != "restricted_exec" {
		t.Fatalf("unexpected tool name: %s", name)
	}
	if _, exists := args["command1"]; !exists {
		t.Fatalf("expected command1 in args")
	}
}

func TestParseToolCallNormalizesNestedAndInferredTypes(t *testing.T) {
	text := `[TOOL_CALLS]restricted_exec[ARGS]{
  "command1":{"file":"/codebase/go/internal/server/server.go","start_line":1,"end_line":100},
  "command2":{"rg":{"path":"/codebase/go","pattern":"SearchArgs"}}
}`

	_, _, args, ok := parseToolCall(text)
	if !ok {
		t.Fatalf("expected parse success")
	}

	c1, ok := args["command1"].(map[string]any)
	if !ok {
		t.Fatalf("expected command1 object")
	}
	if c1["type"] != "readfile" {
		t.Fatalf("expected command1 type readfile, got %#v", c1["type"])
	}

	c2, ok := args["command2"].(map[string]any)
	if !ok {
		t.Fatalf("expected command2 object")
	}
	if c2["type"] != "rg" {
		t.Fatalf("expected command2 type rg, got %#v", c2["type"])
	}
}

func TestParseToolCallRepairsMalformedCommandTypeLiteral(t *testing.T) {
	text := `[TOOL_CALLS]restricted_exec[ARGS]{"command1":{"rg","pattern":"x","path":"/codebase","type":"rg"}}`

	_, _, args, ok := parseToolCall(text)
	if !ok {
		t.Fatalf("expected parse success after sanitization")
	}
	c1, ok := args["command1"].(map[string]any)
	if !ok {
		t.Fatalf("expected command1 object")
	}
	if c1["type"] != "rg" {
		t.Fatalf("expected command1 type rg, got %#v", c1["type"])
	}
}

func TestParseToolCallSalvagesValidCommandsWhenOneIsMalformed(t *testing.T) {
	text := `[TOOL_CALLS]restricted_exec[ARGS]{
  "command1":{"type":"readfile","file":"/codebase/a.go","start_line":1,"end_line":20},
  "command2":{"exclude":[],"path":"/codebase/go/internal/windsurf","rg"}
}`

	_, _, args, ok := parseToolCall(text)
	if !ok {
		t.Fatalf("expected parse success via command-level salvage")
	}
	c1, ok := args["command1"].(map[string]any)
	if !ok {
		t.Fatalf("expected command1 object")
	}
	if c1["type"] != "readfile" {
		t.Fatalf("expected command1 type readfile, got %#v", c1["type"])
	}
}

func TestParseAnswerSupportsDoubleAndSingleQuotes(t *testing.T) {
	projectRoot := t.TempDir()
	xml := `<ANSWER>
<file path="/codebase/a.go"><range>1-10</range></file>
<file path='/codebase/b.go'><range>20-30</range></file>
</ANSWER>`

	result := parseAnswer(xml, projectRoot)
	if len(result.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(result.Files))
	}
	if result.Files[0].Path != "a.go" {
		t.Fatalf("unexpected first file path: %s", result.Files[0].Path)
	}
	if result.Files[1].Path != "b.go" {
		t.Fatalf("unexpected second file path: %s", result.Files[1].Path)
	}
	if result.Files[0].FullPath != filepath.Join(projectRoot, "a.go") {
		t.Fatalf("unexpected first full path: %s", result.Files[0].FullPath)
	}
	if len(result.Files[0].Ranges) != 1 || result.Files[0].Ranges[0] != [2]int{1, 10} {
		t.Fatalf("unexpected first ranges: %#v", result.Files[0].Ranges)
	}
}

func TestParseAnswerFallsBackToPlainTextPaths(t *testing.T) {
	projectRoot := t.TempDir()
	text := "Main entry is `/codebase/go/cmd/fast-context-mcp/main.go`, " +
		"and service startup is in /codebase/go/internal/server/server.go."

	result := parseAnswer(text, projectRoot)
	if len(result.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(result.Files))
	}
	if result.Files[0].Path != "go/cmd/fast-context-mcp/main.go" {
		t.Fatalf("unexpected first file path: %s", result.Files[0].Path)
	}
	if result.Files[1].Path != "go/internal/server/server.go" {
		t.Fatalf("unexpected second file path: %s", result.Files[1].Path)
	}
	if len(result.Files[0].Ranges) != 0 || len(result.Files[1].Ranges) != 0 {
		t.Fatalf("expected no ranges in fallback parse, got %#v / %#v", result.Files[0].Ranges, result.Files[1].Ranges)
	}
}

func TestParseAnswerFallbackDeduplicatesPaths(t *testing.T) {
	projectRoot := t.TempDir()
	text := "See /codebase/a.go and `/codebase/a.go`."

	result := parseAnswer(text, projectRoot)
	if len(result.Files) != 1 {
		t.Fatalf("expected 1 unique file, got %d", len(result.Files))
	}
	if result.Files[0].Path != "a.go" {
		t.Fatalf("unexpected file path: %s", result.Files[0].Path)
	}
}
