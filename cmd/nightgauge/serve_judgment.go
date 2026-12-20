package main

// The judgment stage's model call (#3477 Part D). internal/judgment builds the
// bounded context and validates the answer; this provider is the one place a
// model is called. The run has no tool at all: a Write tool takes absolute
// paths, so a working directory would confine nothing. The answer is the
// reply on stdout.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/credshape"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/judgment"
	"github.com/nightgauge/nightgauge/internal/layout"
)

// judgmentStageName resolves the adapter (pipeline.stage_adapters.judgment,
// else the global default) and names the run in logs.
const judgmentStageName = "judgment"

const (
	// judgmentTimeout bounds one judgment call.
	judgmentTimeout = 5 * time.Minute
	// judgmentExitGrace bounds the wait for a finished or killed run's pipes.
	judgmentExitGrace = 5 * time.Second
	// judgmentStreamLineMax bounds one line of the reply stream.
	judgmentStreamLineMax = 4 << 20
	// judgmentOutputMax bounds each captured stream of one run.
	judgmentOutputMax = 16 << 20
	// The log holds the run's records, so it is the daemon user's alone.
	judgmentLogDirPerm  = 0o700
	judgmentLogFilePerm = 0o600
)

// judgmentWithheldEnv is withheld on top of what a stage's adapter withholds:
// a stage keeps its forge token for gh, and this run has no tool to use one.
var judgmentWithheldEnv = map[string]bool{
	"GH_TOKEN": true, "GITHUB_TOKEN": true, "GH_ENTERPRISE_TOKEN": true,
	"GITHUB_ENTERPRISE_TOKEN": true, "GITLAB_TOKEN": true,
}

// judgmentCall is one model run: a command, its whole input and where it runs.
type judgmentCall struct {
	name    string
	args    []string
	env     []string
	dir     string
	stdin   string
	logPath string
}

// judgmentSpawn runs a call and returns its stdout.
type judgmentSpawn func(ctx context.Context, call judgmentCall) ([]byte, error)

// spawnJudgmentProvider makes one fresh adapter run per event: no session is
// reused, so no history can accumulate between events.
type spawnJudgmentProvider struct {
	root    string
	runner  adapters.SkillRunner // whose credential environment the run gets
	builder adapters.ConversationBuilder
	spawn   judgmentSpawn
}

// Decide implements judgment.Provider. The turn is built with no built-in
// tool, no MCP server and no allow rule, in restricted mode, so no text in the
// context can make it read or write anything. It runs in a fresh, empty
// temporary directory and its reply is the answer.
func (p spawnJudgmentProvider) Decide(ctx context.Context, key, bounded string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "nightgauge-judgment-")
	if err != nil {
		return nil, fmt.Errorf("judgment work directory: %w", err)
	}
	defer os.RemoveAll(dir)
	logPath, err := p.logPath(key)
	if err != nil {
		return nil, err
	}
	// The zero options are the confinement: no Tools, no AllowedTools, no MCP.
	name, args, extra := p.builder.BuildConversationTurn(adapters.ConversationTurnOptions{})
	ctx, cancel := context.WithTimeout(ctx, judgmentTimeout)
	defer cancel()
	out, err := p.spawn(ctx, judgmentCall{
		name: name, args: args, dir: dir, logPath: logPath,
		env:   p.environ(os.Environ(), extra, dir),
		stdin: judgment.Prompt(bounded),
	})
	if err != nil {
		return nil, fmt.Errorf("the judgment run failed, so its output is not trusted (see %s): %w", logPath, err)
	}
	answer, err := judgmentReply(out)
	if err != nil {
		return nil, fmt.Errorf("no answer from the judgment run (see %s): %w", logPath, err)
	}
	return answer, nil
}

// logPath is the run's log: under the clone's logs, or, for a workspace root
// that is not a checkout, a fresh temporary file. A predictable name in a
// shared temporary directory could be planted by another user.
func (p spawnJudgmentProvider) logPath(key string) (string, error) {
	logDir, err := layout.CloneLogsDir(p.root)
	if err == nil {
		err = os.MkdirAll(logDir, judgmentLogDirPerm)
	}
	if err == nil {
		return filepath.Join(logDir, fmt.Sprintf("judgment-%s.log", key)), nil
	}
	f, err := os.CreateTemp("", "nightgauge-judgment-*.log")
	if err != nil {
		return "", fmt.Errorf("judgment log: %w", err)
	}
	defer f.Close()
	return f.Name(), nil
}

// environ is base less what a stage's adapter withholds and the forge tokens,
// plus the builder's own variables.
func (p spawnJudgmentProvider) environ(base []string, extra map[string]string, dir string) []string {
	withhold := adapters.StageEnvWithhold(p.runner, adapters.RunOptions{WorktreeDir: dir, Stage: judgmentStageName})
	env := []string{} // never nil: a nil Env inherits everything
	for _, kv := range base {
		if k, _, _ := strings.Cut(kv, "="); !judgmentWithheldEnv[k] && !withhold(k) {
			env = append(env, kv)
		}
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// runJudgmentCall runs the call with os/exec and writes both streams to its
// log with credential shapes redacted: the reply is stored there before any
// field of it is validated (ADR-016).
func runJudgmentCall(ctx context.Context, call judgmentCall) ([]byte, error) {
	logFile, err := os.OpenFile(call.logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND, judgmentLogFilePerm)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	out, stderr := &boundedOutput{max: judgmentOutputMax}, &boundedOutput{max: judgmentOutputMax}
	cmd := exec.CommandContext(ctx, call.name, call.args...)
	cmd.Dir, cmd.Env = call.dir, call.env
	cmd.Stdin = strings.NewReader(call.stdin)
	cmd.Stdout = out
	cmd.Stderr = stderr
	cmd.WaitDelay = judgmentExitGrace
	runErr := cmd.Run()
	// Whole, not chunk by chunk: a credential split across two writes would
	// keep both halves.
	if _, err := io.WriteString(logFile, credshape.RedactEgress(out.String())+credshape.RedactEgress(stderr.String())); err != nil {
		return nil, fmt.Errorf("write the judgment log: %w", err)
	}
	if runErr != nil {
		return nil, runErr
	}
	if out.cut {
		// A reply that was cut is no answer.
		return nil, fmt.Errorf("the run wrote more than %d bytes", judgmentOutputMax)
	}
	return out.Bytes(), nil
}

// boundedOutput keeps the first max bytes written to it and discards the
// rest, so a run that streams without end cannot grow the daemon with it.
type boundedOutput struct {
	bytes.Buffer
	max int
	cut bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); len(p) > room {
		b.cut = true
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// ReadFrom keeps io.Copy from reaching the embedded buffer's unbounded one.
func (b *boundedOutput) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{b}, r)
}

// judgmentReply is the final result of a Claude stream-json reply. A stream
// with no successful result is no answer, whatever text it carried.
func judgmentReply(stream []byte) ([]byte, error) {
	type result struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
	}
	var last *result
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(nil, judgmentStreamLineMax)
	for sc.Scan() {
		var r result
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Type == "result" {
			last = &r
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read the reply stream: %w", err)
	}
	switch {
	case last == nil:
		return nil, errors.New("the stream has no result")
	case last.IsError || last.Subtype != "success":
		return nil, fmt.Errorf("the run ended %q", last.Subtype)
	case strings.TrimSpace(last.Result) == "":
		return nil, errors.New("the result is empty")
	}
	return []byte(last.Result), nil
}

// newJudgmentProvider resolves the adapter for the judgment stage. An adapter
// that cannot build a turn with no tools is refused with the reason: judgment
// is then off, and never falls back to a run that has tools.
func newJudgmentProvider(cfg *config.Config, root string) (judgment.Provider, error) {
	reg := adapters.NewRegistry()
	name, _, err := reg.ResolveName("", config.ResolveStageAdapter(cfg, judgmentStageName, os.Getenv).Adapter)
	if err != nil {
		return nil, err
	}
	builder, ok := reg.ConversationBuilder(name)
	if !ok || builder.ConversationStreamFormat() != adapters.ConversationStreamClaude {
		return nil, fmt.Errorf("adapter %s cannot run a turn with no tools (adapters that can: %s)",
			name, strings.Join(reg.ConversationAdapters(), ", "))
	}
	runner, err := reg.Get(name)
	if err != nil {
		return nil, err
	}
	return spawnJudgmentProvider{root: root, runner: runner, builder: builder, spawn: runJudgmentCall}, nil
}
