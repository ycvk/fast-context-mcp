package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"fast-context-mcp/go/internal/search"
	"fast-context-mcp/go/internal/windsurf"
)

type Config struct {
	RootDir     string
	MaxTurns    int
	MaxCommands int
	TimeoutMS   int
}

type Service struct {
	cfg Config
}

type SearchArgs struct {
	Query       string `json:"query" jsonschema:"Natural language search query."`
	ProjectPath string `json:"project_path,omitempty" jsonschema:"Absolute path to project root. Empty means current project root."`
	TreeDepth   int    `json:"tree_depth,omitempty" jsonschema:"Directory tree depth for initial repo map. Range: 1-6. Default: 3."`
	MaxTurns    int    `json:"max_turns,omitempty" jsonschema:"Search rounds. Range: 1-5."`
	MaxResults  int    `json:"max_results,omitempty" jsonschema:"Maximum number of files to return. Range: 1-30. Default: 10."`
}

func New(cfg Config) *Service {
	root := cfg.RootDir
	if root == "" {
		root = "."
	}

	cfg.RootDir = root
	cfg.MaxTurns = clampInt(cfg.MaxTurns, 1, 5, 3)
	cfg.MaxCommands = clampInt(cfg.MaxCommands, 1, 20, 8)
	cfg.TimeoutMS = clampInt(cfg.TimeoutMS, 1000, 300000, 30000)

	return &Service{
		cfg: cfg,
	}
}

func (s *Service) Instructions() string {
	return "Go MCP server for fast-context. " +
		"MCP protocol stack is powered by official github.com/modelcontextprotocol/go-sdk. " +
		"fast_context_search is implemented in native Go. " +
		"extract_windsurf_key is implemented in native Go. " +
		"This repository no longer depends on Node.js runtime."
}

func (s *Service) FastContextSearch(ctx context.Context, args SearchArgs) (string, error) {
	query := args.Query
	if query == "" {
		return "", fmt.Errorf("query is required")
	}

	projectPath := args.ProjectPath
	if projectPath == "" {
		projectPath = s.cfg.RootDir
	}
	if !filepath.IsAbs(projectPath) {
		projectPath = filepath.Join(s.cfg.RootDir, projectPath)
	}
	if st, err := os.Stat(projectPath); err != nil || !st.IsDir() {
		return "", fmt.Errorf("project path does not exist: %s", projectPath)
	}

	treeDepth := clampInt(args.TreeDepth, 1, 6, 3)
	maxTurns := clampInt(args.MaxTurns, 1, 5, s.cfg.MaxTurns)
	maxResults := clampInt(args.MaxResults, 1, 30, 10)
	apiKey := resolveAPIKey()
	opts := search.SearchOptions{
		Query:       query,
		ProjectRoot: projectPath,
		APIKey:      apiKey,
		MaxTurns:    maxTurns,
		MaxCommands: s.cfg.MaxCommands,
		MaxResults:  maxResults,
		TreeDepth:   treeDepth,
		TimeoutMS:   s.cfg.TimeoutMS,
	}

	type result struct {
		text string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		text, err := search.SearchWithContent(opts)
		ch <- result{text: text, err: err}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case out := <-ch:
		return out.text, out.err
	}
}

func (s *Service) ExtractWindsurfKey() (text string, isError bool) {
	info := windsurf.ExtractKey("")
	return windsurf.FormatExtractKeyOutput(info), info.Error != ""
}

func resolveAPIKey() string {
	if env := os.Getenv("WINDSURF_API_KEY"); env != "" {
		return env
	}
	info := windsurf.ExtractKey("")
	if info.Error == "" {
		return info.APIKey
	}
	return ""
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
