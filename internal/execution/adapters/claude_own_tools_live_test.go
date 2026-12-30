//go:build claude_integration

package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Run with: go test -tags claude_integration -run TestClaudeOwnToolsLive ./internal/execution/adapters/
// It spends three short Haiku turns and needs node and an authenticated claude CLI.

// stubMcpServer is a stdio MCP server with no tools, for node -e.
const stubMcpServer = `require("readline").createInterface({ input: process.stdin }).on("line", (line) => {
  const m = JSON.parse(line);
  if (m.id === undefined) return;
  const result = m.method === "initialize"
    ? { protocolVersion: m.params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "stub", version: "1" } }
    : { tools: [] };
  console.log(JSON.stringify({ jsonrpc: "2.0", id: m.id, result }));
});`

// TestClaudeOwnToolsLive reads what the real CLI says it started with. It keeps
// the operator's HOME and settings, so that account's servers and tools are
// there to be left out.
func TestClaudeOwnToolsLive(t *testing.T) {
	for _, name := range []string{"claude", "node"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is not on PATH, so nothing here can be proven", name)
		}
	}
	noIncludeCache(t)
	// The server connects only if the CLI expands the reference in the file it is
	// given. claudeLiveEnv passes CLAUDE_ names on.
	t.Setenv("CLAUDE_OWN_TOOLS_LIVE_COMMAND", "node")
	declared, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"declared": map[string]any{"command": "${CLAUDE_OWN_TOOLS_LIVE_COMMAND}", "args": []string{"-e", stubMcpServer}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	worktree := t.TempDir()
	writeClaudeTestFile(t, filepath.Join(worktree, ".mcp.json"), declared)
	config, warnings, err := WriteClaudeMcpConfig(worktree)
	if err != nil || len(warnings) > 0 {
		t.Fatalf("WriteClaudeMcpConfig: %v, warnings %q", err, warnings)
	}
	t.Cleanup(func() { _ = os.Remove(config) })

	// Without the limits the CLI finds the server by itself, so a reviewer that
	// has none was kept from it.
	t.Run("control", func(t *testing.T) {
		got := claudeLiveInit(t, worktree, []string{
			"-p", "--no-session-persistence", "--output-format", "stream-json", "--verbose",
			"--model", "haiku", "--max-turns", "1",
		}, nil)
		if !slices.Contains(got.servers(), "declared connected") {
			t.Errorf("servers = %q, want the repository's among them", got.servers())
		}
	})
	for name, tc := range map[string]struct {
		opts    RunOptions
		servers []string
	}{
		"stage":    {RunOptions{ClaudeMcpConfig: config}, []string{"declared connected"}},
		"reviewer": {RunOptions{AllowedTools: []string{"Read", "Glob", "Grep", "Write"}, OnlyAllowedTools: true}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			tc.opts.Model, tc.opts.MaxTurns = "haiku", 1
			_, args, env := NewClaudeAdapter().BuildCommand(tc.opts)
			got := claudeLiveInit(t, worktree, args, env)
			if !slices.Equal(got.servers(), tc.servers) {
				t.Errorf("servers = %q, want %q", got.servers(), tc.servers)
			}
			for _, tool := range got.Tools {
				if slices.Contains(claudeAccountTools, tool) {
					t.Errorf("%s reaches the operator's account", tool)
				}
				if tc.opts.OnlyAllowedTools && !slices.Contains(tc.opts.AllowedTools, tool) {
					t.Errorf("%s was not given to this process", tool)
				}
			}
			if len(got.Tools) == 0 {
				t.Error("the CLI listed no tools at all")
			}
		})
	}
}

// claudeInit is the event a claude process opens its stream with.
type claudeInit struct {
	Subtype    string   `json:"subtype"`
	Tools      []string `json:"tools"`
	McpServers []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"mcp_servers"`
}

func (e claudeInit) servers() []string {
	var out []string
	for _, s := range e.McpServers {
		out = append(out, s.Name+" "+s.Status)
	}
	return out
}

// claudeLiveInit runs one short turn and returns its init event. Of the
// adapter's environment it sets only claudeOwnToolsEnv: the NIGHTGAUGE_ names
// stay out for the reason claudeLiveEnv gives.
func claudeLiveInit(t *testing.T, cwd string, args []string, env map[string]string) claudeInit {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = cwd
	cmd.Stdin = strings.NewReader("Reply ok.")
	cmd.Env = claudeLiveEnv(t)
	for name := range claudeOwnToolsEnv {
		if value, ok := env[name]; ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("claude did not complete: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	for _, line := range bytes.Split(stdout.Bytes(), []byte("\n")) {
		var e claudeInit
		if json.Unmarshal(line, &e) == nil && e.Subtype == "init" {
			return e
		}
	}
	t.Fatalf("no init event in the stream:\n%s", stdout.String())
	return claudeInit{}
}
