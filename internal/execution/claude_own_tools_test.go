package execution

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/state"
)

// mcpConfigAdapter records the MCP config a dispatch was built with, and what
// the file held at that moment.
type mcpConfigAdapter struct {
	stubClaudeAdapter
	config string
}

func (a *mcpConfigAdapter) BuildCommand(opts adapters.RunOptions) (string, []string, map[string]string) {
	if opts.ClaudeMcpConfig != "" {
		raw, err := os.ReadFile(opts.ClaudeMcpConfig)
		if err != nil {
			a.config = err.Error()
		} else {
			a.config = string(raw)
		}
	}
	return a.stubClaudeAdapter.BuildCommand(opts)
}

// A claude stage is started with the MCP servers of its own worktree, in a file
// that is gone once the stage has ended. No other adapter is given one.
func TestRunStageGivesClaudeTheWorktreesMcpServers(t *testing.T) {
	t.Cleanup(adapters.SwapClaudeManagedDirForTest(t.TempDir()))
	for _, tc := range []struct {
		adapter, mcpJSON, want string
	}{
		{"claude", `{"mcpServers":{"db":{"command":"db-server"}}}`, `{"mcpServers":{"db":{"command":"db-server"}}}`},
		{"claude-sdk", `{"mcpServers":{"db":{"command":"db-server"}}}`, `{"mcpServers":{"db":{"command":"db-server"}}}`},
		{"claude", "", ""},
		{"fake", `{"mcpServers":{"db":{"command":"db-server"}}}`, ""},
	} {
		t.Run(tc.adapter+"/"+tc.mcpJSON, func(t *testing.T) {
			repo := realGitRepo(t)
			if tc.mcpJSON != "" {
				if err := os.WriteFile(filepath.Join(repo, ".mcp.json"), []byte(tc.mcpJSON), 0o644); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, repo, "add", ".mcp.json")
				gittest.Run(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "servers")
			}
			adapter := &mcpConfigAdapter{stubClaudeAdapter: stubClaudeAdapter{name: tc.adapter, script: "true"}}
			m := NewManager(repo, adapter)
			m.claudePluginDir = func() string { return "" }
			m.claudePluginStamp = func() bool { return false }
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if _, err := m.RunStage(ctx, StageOptions{
				Repo: "acme/repo", IssueNumber: 41, Stage: "feature-dev", Timeout: 60 * time.Second,
				Runtime: state.NewRuntimeState("acme/repo", 41, "", "01890a5d-ac96-774b-bcce-b302099a8059"),
			}); err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(adapter.config) != tc.want {
				t.Errorf("MCP config = %q, want %q", adapter.config, tc.want)
			}
			if path := adapter.got.ClaudeMcpConfig; path != "" {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("%s outlived its stage (%v)", path, err)
				}
			}
		})
	}
}
