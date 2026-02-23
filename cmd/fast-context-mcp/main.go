package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"fast-context-mcp/go/internal/server"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	rootDir, err := detectRootDir()
	if err != nil {
		log.Fatalf("resolve project root: %v", err)
	}

	service := server.New(server.Config{
		RootDir:     rootDir,
		MaxTurns:    readIntEnv("FC_MAX_TURNS", 5),
		MaxCommands: readIntEnv("FC_MAX_COMMANDS", 8),
		TimeoutMS:   readIntEnv("FC_TIMEOUT_MS", 30000),
	})

	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "windsurf-fast-context-go",
		Version: "1.0.0",
	}, &mcp.ServerOptions{
		Instructions: service.Instructions(),
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{
				ListChanged: false,
			},
		},
	})

	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "fast_context_search",
		Description: "AI-driven semantic code search using Windsurf's Devstral model.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args server.SearchArgs) (*mcp.CallToolResult, any, error) {
		text, err := service.FastContextSearch(ctx, args)
		if err != nil {
			return toolTextResult(err.Error(), true), nil, nil
		}
		return toolTextResult(text, strings.HasPrefix(text, "Error:")), nil, nil
	})

	mcp.AddTool(mcpServer, &mcp.Tool{
		Name:        "extract_windsurf_key",
		Description: "Extract Windsurf API Key from local installation.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args struct{}) (*mcp.CallToolResult, any, error) {
		text, isError := service.ExtractWindsurfKey()
		return toolTextResult(text, isError), nil, nil
	})

	if err := mcpServer.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Printf("MCP server failed: %v", err)
	}
}

func readIntEnv(name string, defaultValue int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return defaultValue
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return defaultValue
	}
	return value
}

func detectRootDir() (string, error) {
	if envRoot := strings.TrimSpace(os.Getenv("FC_PROJECT_ROOT")); envRoot != "" {
		abs, err := filepath.Abs(envRoot)
		if err != nil {
			return "", err
		}
		if dirExists(abs) {
			return abs, nil
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.Clean(cwd), nil
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func toolTextResult(text string, isError bool) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: isError,
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
	}
}
