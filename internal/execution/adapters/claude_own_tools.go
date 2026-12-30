package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/execution/codexprovision"
	"github.com/nightgauge/nightgauge/internal/skillrender"
)

// A claude process starts with the tools its run declares, not with the
// operator's. Left alone, the CLI also starts the MCP servers of the user's
// settings, plugins and account, and has built-in tools that act on that
// account. --allowedTools only pre-approves tools, so it removes none of them.
// Three things together do:
//
//   - --strict-mcp-config starts no MCP server but those --mcp-config names,
//     which are the repository's own (WriteClaudeMcpConfig);
//   - claudeOwnToolsEnv turns off the account's connectors and artifacts, which
//     have no flag;
//   - deny rules cover claudeAccountTools, and every MCP tool in a process that
//     starts no server.
//
// The SDK and the extension start claude too. Their twin is
// packages/nightgauge-sdk/src/cli/adapters/claudeOwnTools.ts, and
// testdata/claude-own-tools.json holds both to the same answers.

// claudeOwnToolsEnv is set on every claude process.
var claudeOwnToolsEnv = map[string]string{
	"CLAUDE_CODE_DISABLE_ARTIFACT": "1",
	"ENABLE_CLAUDEAI_MCP_SERVERS":  "false",
}

// claudeAccountTools are the built-in tools that reach past the run, to the
// operator's account, phone or other sessions.
var claudeAccountTools = []string{
	"ListAgents", "PushNotification", "RemoteTrigger", "SavePlugin", "SendMessage",
}

const (
	claudeDenyFlag   = "--disallowedTools"
	claudeAllMcpRule = "mcp__*"
)

// withClaudeOwnTools limits a claude argv to the run's own tools.
func withClaudeOwnTools(args []string, opts RunOptions) []string {
	deny := slices.Clone(claudeAccountTools)
	managed := claudeManagedMcpInstalled()
	if !managed {
		args = append(args, "--strict-mcp-config")
		if opts.ClaudeMcpConfig != "" {
			args = append(args, "--mcp-config", opts.ClaudeMcpConfig)
		}
	}
	if opts.OnlyAllowedTools {
		args = append(args, "--tools", strings.Join(opts.AllowedTools, ","))
	}
	if opts.OnlyAllowedTools || (!managed && opts.ClaudeMcpConfig == "") {
		deny = append(deny, claudeAllMcpRule)
	}
	// One flag with one value: the skills tree's deny rules are already there.
	if i := slices.Index(args, claudeDenyFlag); i >= 0 && i+1 < len(args) {
		args[i+1] += "," + strings.Join(deny, ",")
		return args
	}
	return append(args, claudeDenyFlag, strings.Join(deny, ","))
}

// WriteClaudeMcpConfig writes the MCP servers a claude process in worktreeDir
// starts with to a private file and returns its path, "" when there are none.
// The caller removes the file once the process has exited. warnings names each
// declared server that does not start, never a value.
//
// The servers are the repository's, from the files every other adapter reads.
// They are written as declared, ${VAR} references included, so no variable's
// value reaches the file.
func WriteClaudeMcpConfig(worktreeDir string) (path string, warnings []string, err error) {
	if claudeManagedMcpInstalled() {
		return "", nil, nil
	}
	declared, warnings := codexprovision.ReadPipelineMcpServersJSON(worktreeDir)
	if len(declared) == 0 {
		return "", warnings, nil
	}
	off, unreadable := claudeDisabledMcpServers(worktreeDir)
	if unreadable != "" {
		return "", append(warnings, fmt.Sprintf(
			"no MCP server of the repository is started: %s cannot be read, and it may turn one off", unreadable)), nil
	}
	servers := map[string]json.RawMessage{}
	for _, name := range slices.Sorted(maps.Keys(declared)) {
		if off[name] {
			continue
		}
		if problem := claudeMcpServerProblem(declared[name]); problem != "" {
			warnings = append(warnings, fmt.Sprintf("MCP server %q is not started: %s", name, problem))
			continue
		}
		servers[name] = declared[name]
	}
	if len(servers) == 0 {
		return "", warnings, nil
	}
	body, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return "", warnings, fmt.Errorf("the repository's MCP servers: %w", err)
	}
	f, err := os.CreateTemp("", "nightgauge-mcp-*.json") // mode 0600
	if err != nil {
		return "", warnings, fmt.Errorf("the repository's MCP servers could not be written: %w", err)
	}
	_, err = f.Write(body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", warnings, fmt.Errorf("the repository's MCP servers could not be written: %w", err)
	}
	return f.Name(), warnings, nil
}

// claudeMcpServerProblem is why Claude Code would skip a declared server, or
// "". The CLI reports a skipped server only inside its event stream.
func claudeMcpServerProblem(raw json.RawMessage) string {
	var s struct{ Type, Command, URL string }
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) || json.Unmarshal(raw, &s) != nil {
		return "its entry is not an object with text fields"
	}
	switch {
	case s.Type == "sdk":
		return "only a host application can register an sdk server"
	case s.Command == "" && s.URL == "":
		return "it names neither a command nor a url"
	case s.Command == "" && s.Type == "":
		return `it has a url but no type (add "type": "http")`
	}
	return ""
}

// claudeDisabledMcpServers are the repository servers turned off in a settings
// file. Claude Code applies disabledMcpjsonServers to .mcp.json itself, but not
// to a file passed with --mcp-config. (It does apply an organization's allow and
// deny lists there.)
//
// A broken file of the user or the repository turns off none, as in the CLI. One
// that an organization installed may turn off any server, so unreadable names it.
func claudeDisabledMcpServers(worktreeDir string) (off map[string]bool, unreadable string) {
	off = map[string]bool{}
	files := []string{
		filepath.Join(worktreeDir, ".claude", "settings.json"),
		filepath.Join(worktreeDir, ".claude", "settings.local.json"),
	}
	userDir := os.Getenv(skillrender.ClaudeConfigDirEnv)
	if userDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			userDir = filepath.Join(home, ".claude")
		}
	}
	if userDir != "" {
		// The second is the CLI's copy of the settings an organization serves.
		// Running sessions rewrite it, so a broken one is no policy.
		files = append(files, filepath.Join(userDir, "settings.json"), filepath.Join(userDir, "remote-settings.json"))
	}
	for _, file := range files {
		_ = addClaudeDisabledMcpServers(off, file)
	}
	installed, unreadable := claudeManagedSettingsFiles()
	for _, file := range installed {
		if addClaudeDisabledMcpServers(off, file) != nil {
			return off, file
		}
	}
	return off, unreadable
}

// addClaudeDisabledMcpServers adds the servers one settings file turns off. A
// missing or empty file turns off none.
func addClaudeDisabledMcpServers(off map[string]bool, file string) error {
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var raw []byte
	var err error
	if filepath.Ext(file) == ".plist" { // a configuration profile
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		raw, err = exec.CommandContext(ctx, "/usr/bin/plutil", "-convert", "json", "-o", "-", file).Output()
	} else {
		raw, err = os.ReadFile(file)
	}
	if err != nil {
		return err
	}
	if raw = bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\uFEFF"))); len(raw) == 0 {
		return nil
	}
	var settings struct {
		Disabled any `json:"disabledMcpjsonServers"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return err
	}
	names, isList := settings.Disabled.([]any)
	if !isList {
		names = []any{settings.Disabled} // one name may stand alone
	}
	for _, n := range names {
		if name, ok := n.(string); ok {
			off[name] = true
		}
	}
	return nil
}

// claudeManagedSettingsFiles are the settings files an organization can install
// on this machine: managed-settings.json, the drop-ins beside it and, on macOS,
// a configuration profile for the user or the machine. unreadable is the drop-in
// directory when it cannot be listed.
func claudeManagedSettingsFiles() (files []string, unreadable string) {
	files = []string{filepath.Join(claudeManagedDir, "managed-settings.json")}
	dropIns := filepath.Join(claudeManagedDir, "managed-settings.d")
	entries, err := os.ReadDir(dropIns)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		unreadable = dropIns
	}
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".json") && !strings.HasPrefix(name, ".") {
			files = append(files, filepath.Join(dropIns, name))
		}
	}
	if runtime.GOOS == "darwin" {
		const profile = "com.anthropic.claudecode.plist"
		files = append(files, filepath.Join(claudeManagedPreferencesDir, profile))
		if u, err := user.Current(); err == nil {
			files = append(files, filepath.Join(claudeManagedPreferencesDir, u.Username, profile))
		}
	}
	return files, unreadable
}

// claudeManagedDir is where an organization installs the Claude Code files that
// outrank every other setting.
var claudeManagedDir = func() string {
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/ClaudeCode"
	case "windows":
		return `C:\Program Files\ClaudeCode`
	}
	return "/etc/claude-code"
}()

// claudeManagedPreferencesDir is where macOS keeps installed profiles.
var claudeManagedPreferencesDir = "/Library/Managed Preferences"

// claudeManagedMcpInstalled reports whether an organization's managed-mcp.json
// decides the MCP servers. The CLI then refuses to start with
// --strict-mcp-config, so a process gets no MCP flag and the servers that file
// names.
func claudeManagedMcpInstalled() bool {
	_, err := os.Stat(filepath.Join(claudeManagedDir, "managed-mcp.json"))
	return err == nil
}

// SwapClaudeManagedDirForTest points this process at another directory of
// managed Claude Code files, profiles included, and returns what restores the
// machine's own.
func SwapClaudeManagedDirForTest(dir string) (restore func()) {
	savedDir, savedPreferences := claudeManagedDir, claudeManagedPreferencesDir
	claudeManagedDir, claudeManagedPreferencesDir = dir, dir
	return func() { claudeManagedDir, claudeManagedPreferencesDir = savedDir, savedPreferences }
}
