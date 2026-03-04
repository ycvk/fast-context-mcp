package search

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"fast-context-mcp/go/internal/windsurf"
)

type protocolConfig struct {
	AppVersion       string
	AppVersionSource string
	LSVersion        string
	Locale           string
	Model            string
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

type cachedSystemInfo struct {
	Release string
	Version string
	Machine string
}

var getCachedSystemInfo = sync.OnceValue(func() cachedSystemInfo {
	release := runtime.GOOS
	version := runtime.Version()
	machine := mapNodeArch(runtime.GOARCH)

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
	return cachedSystemInfo{Release: release, Version: version, Machine: machine}
})

func systemReleaseVersionMachine() (release string, version string, machine string) {
	info := getCachedSystemInfo()
	return info.Release, info.Version, info.Machine
}

var getCachedCPUModel = sync.OnceValue(func() string {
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
})

func detectCPUModel() string {
	return getCachedCPUModel()
}

var getCachedTotalMemory = sync.OnceValue(func() uint64 {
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
})

func detectTotalMemory() uint64 {
	return getCachedTotalMemory()
}
