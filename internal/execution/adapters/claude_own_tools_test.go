package adapters

import (
	"encoding/json"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type claudeOwnToolsFixture struct {
	Env  map[string]string `json:"env"`
	Args []struct {
		Name      string   `json:"name"`
		Args      []string `json:"args"`
		McpConfig string   `json:"mcp_config"`
		Managed   bool     `json:"managed"`
		WantArgs  []string `json:"want_args"`
	} `json:"args"`
	Servers []struct {
		Name         string                     `json:"name"`
		OS           string                     `json:"os"`
		Files        map[string]json.RawMessage `json:"files"`
		UserFiles    map[string]json.RawMessage `json:"user_files"`
		ManagedFiles map[string]json.RawMessage `json:"managed_files"`
		Want         map[string]any             `json:"want"`
		WantWarnings []string                   `json:"want_warnings"`
	} `json:"servers"`
}

func readClaudeOwnToolsFixture(t *testing.T) claudeOwnToolsFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "claude-own-tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f claudeOwnToolsFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Args) == 0 || len(f.Servers) == 0 {
		t.Fatal("the fixture has no cases")
	}
	return f
}

// claudeManagedFiles points the test at a managed directory of its own, with
// managed-mcp.json in it when installed is true.
func claudeManagedFiles(t *testing.T, installed bool) string {
	t.Helper()
	dir := t.TempDir()
	if installed {
		writeClaudeTestFile(t, filepath.Join(dir, "managed-mcp.json"), []byte(`{"mcpServers":{}}`))
	}
	t.Cleanup(SwapClaudeManagedDirForTest(dir))
	return dir
}

func writeClaudeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	// A fixture file given as a string is its text; anything else is its JSON.
	var text string
	if json.Unmarshal(content, &text) == nil {
		content = []byte(text)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeOwnToolsArgsFixture(t *testing.T) {
	for _, tc := range readClaudeOwnToolsFixture(t).Args {
		t.Run(tc.Name, func(t *testing.T) {
			claudeManagedFiles(t, tc.Managed)
			want := slices.Clone(tc.WantArgs)
			for i, a := range want {
				want[i] = strings.ReplaceAll(a, "{config}", tc.McpConfig)
			}
			got := withClaudeOwnTools(slices.Clone(tc.Args), RunOptions{ClaudeMcpConfig: tc.McpConfig})
			if !slices.Equal(got, want) {
				t.Errorf("args\n got %q\nwant %q", got, want)
			}
		})
	}
}

func TestWriteClaudeMcpConfigFixture(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range readClaudeOwnToolsFixture(t).Servers {
		if tc.OS != "" && tc.OS != runtime.GOOS {
			continue
		}
		t.Run(tc.Name, func(t *testing.T) {
			worktree, userDir := t.TempDir(), t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", userDir)
			managed := claudeManagedFiles(t, false)
			for dir, files := range map[string]map[string]json.RawMessage{
				worktree: tc.Files, userDir: tc.UserFiles, managed: tc.ManagedFiles,
			} {
				for name, content := range files {
					name = strings.ReplaceAll(name, "{user}", me.Username)
					writeClaudeTestFile(t, filepath.Join(dir, filepath.FromSlash(name)), content)
				}
			}
			for i, w := range tc.WantWarnings {
				tc.WantWarnings[i] = strings.ReplaceAll(w, "{managed}", managed)
			}

			path, warnings, err := WriteClaudeMcpConfig(worktree)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(warnings, tc.WantWarnings) {
				t.Errorf("warnings\n got %q\nwant %q", warnings, tc.WantWarnings)
			}
			if tc.Want == nil {
				if path != "" {
					t.Fatalf("a file was written for no servers: %s", path)
				}
				return
			}
			t.Cleanup(func() { _ = os.Remove(path) })
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("mode = %v, want 0600", info.Mode().Perm())
			}
			if pathWithin(path, worktree) {
				t.Errorf("%s is inside the worktree, where a stage could commit it", path)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				McpServers map[string]any `json:"mcpServers"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.McpServers, tc.Want) {
				t.Errorf("servers\n got %v\nwant %v", got.McpServers, tc.Want)
			}
		})
	}
}

// With no CLAUDE_CONFIG_DIR the user's settings are ~/.claude's.
func TestClaudeDisabledMcpServersReadsTheHomeSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	writeClaudeTestFile(t, filepath.Join(home, ".claude", "settings.json"), []byte(`{"disabledMcpjsonServers":["off"]}`))
	got, unreadable := claudeDisabledMcpServers(t.TempDir())
	if !maps.Equal(got, map[string]bool{"off": true}) || unreadable != "" {
		t.Errorf("disabled = %v, unreadable = %q, want only off", got, unreadable)
	}
}

func TestWriteClaudeMcpConfigReportsAFailedWrite(t *testing.T) {
	worktree := t.TempDir()
	writeClaudeTestFile(t, filepath.Join(worktree, ".mcp.json"), []byte(`{"mcpServers":{"a":{"command":"a"}}}`))
	t.Setenv("TMPDIR", filepath.Join(worktree, "missing"))
	if path, _, err := WriteClaudeMcpConfig(worktree); err == nil {
		t.Errorf("a config that could not be written returned %q and no error", path)
	}
}

// Every claude process, whatever its options, starts with only its own tools:
// both stage adapters and the conversational turn.
func TestEveryClaudeProcessStartsWithOnlyItsOwnTools(t *testing.T) {
	noIncludeCache(t)
	wantEnv := readClaudeOwnToolsFixture(t).Env
	if !maps.Equal(claudeOwnToolsEnv, wantEnv) {
		t.Fatalf("claudeOwnToolsEnv = %v, want the fixture's %v", claudeOwnToolsEnv, wantEnv)
	}
	_, turnArgs, turnEnv := NewClaudeAdapter().BuildConversationTurn(ConversationTurnOptions{})
	type launch struct {
		args []string
		env  map[string]string
	}
	launches := map[string]launch{"conversation": {turnArgs, turnEnv}}
	for _, a := range []SkillRunner{NewClaudeAdapter(), NewClaudeSdkAdapter()} {
		_, args, env := a.BuildCommand(RunOptions{})
		launches[a.Name()] = launch{args, env}
	}
	for name, l := range launches {
		if !slices.Contains(l.args, "--strict-mcp-config") {
			t.Errorf("%s: argv lacks --strict-mcp-config: %q", name, l.args)
		}
		if slices.Contains(l.args, "--mcp-config") {
			t.Errorf("%s: argv names an MCP config with none given: %q", name, l.args)
		}
		for k, v := range wantEnv {
			if l.env[k] != v {
				t.Errorf("%s: %s = %q, want %q", name, k, l.env[k], v)
			}
		}
	}
}

// A reviewer is limited to the tools it is given: no shell, and no MCP tool
// even where an organization's managed file still starts servers.
func TestClaudeOnlyAllowedTools(t *testing.T) {
	noIncludeCache(t)
	tools := []string{"Read", "Glob", "Grep", "Write"}
	for _, managed := range []bool{false, true} {
		claudeManagedFiles(t, managed)
		for _, a := range []SkillRunner{NewClaudeAdapter(), NewClaudeSdkAdapter()} {
			_, args, _ := a.BuildCommand(RunOptions{AllowedTools: tools, OnlyAllowedTools: true})
			if got := flagValues(args, "--tools"); !slices.Equal(got, []string{"Read,Glob,Grep,Write"}) {
				t.Errorf("%s managed=%v: --tools = %q", a.Name(), managed, got)
			}
			deny := flagValues(args, claudeDenyFlag)
			if len(deny) != 1 || !slices.Contains(strings.Split(deny[0], ","), claudeAllMcpRule) {
				t.Errorf("%s managed=%v: %s = %q, want %s denied", a.Name(), managed, claudeDenyFlag, deny, claudeAllMcpRule)
			}
			if got := slices.Contains(args, "--strict-mcp-config"); got == managed {
				t.Errorf("%s managed=%v: --strict-mcp-config present = %v", a.Name(), managed, got)
			}
			_, args, _ = a.BuildCommand(RunOptions{AllowedTools: tools})
			if slices.Contains(args, "--tools") {
				t.Errorf("%s: a stage's built-in tools were limited: %q", a.Name(), args)
			}
		}
	}
}
