package main

// Self-update wiring for serve (#3477 Part A). internal/selfupdate owns the
// state machine; this file binds it to the scheduler, the attention store, the
// machine's CLI, editor and extension bundle, and a re-exec.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/doctor"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/selfupdate"
	"github.com/nightgauge/nightgauge/internal/shippedfiles"
	"github.com/nightgauge/nightgauge/internal/skillrender"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// selfUpdateMarkerName is the pending-verify marker in the workspace's
// pipeline state directory.
const selfUpdateMarkerName = "self-update-pending.json"

// selfUpdateScheduler is what the controller needs from the scheduler.
type selfUpdateScheduler interface {
	selfupdate.Admission
	RaiseSelfUpdateMismatch(want, detail string)
	ResolveSelfUpdateMismatch(evidence string)
	RaiseSelfUpdateInstallFailed(tag, detail string)
	ResolveSelfUpdateInstallFailed(evidence string)
	NoteSupervisor(kind supervisorlog.Kind, text string)
	SetSelfUpdate(u orchestrator.SelfUpdater)
	Start(ctx context.Context) error
	RestoreRepoScope(saved []string) error
}

// selfUpdateDeps are the machine-specific inputs, injected for tests.
type selfUpdateDeps struct {
	Version  string
	LookPath func(string) (string, error)
	Exe      func() (string, error)
	Restart  func(ctx context.Context, cliPath string) error
	// Bundle is the extension directory the editor records as installed.
	Bundle func() (string, error)
	Getenv func(string) string
	// Client resolves the per-repository GitHub client whose credential reads
	// the channel's source; nil leaves GH_TOKEN.
	Client clientResolver
	// ShippedFiles checks the running build's shipped files.
	ShippedFiles func() error
	Installer    selfupdate.Installer // nil → selfupdate.ReleaseInstaller
	Resolver     selfupdate.Resolver  // nil → selfupdate.GitHubResolver
}

// clientResolver resolves a repository's GitHub client.
type clientResolver func(ctx context.Context, owner, repo string) (*gh.Client, error)

// selfUpdateToken returns the credential for source: the per-repository
// client's, the identity the daemon already uses for that repository, else
// GH_TOKEN, else none. It is never logged.
func selfUpdateToken(deps selfUpdateDeps, source string) func(ctx context.Context) string {
	return func(ctx context.Context) string {
		if owner, name, ok := strings.Cut(source, "/"); ok && deps.Client != nil {
			client, err := deps.Client(ctx, owner, name)
			if err == nil && client != nil {
				var token string
				if token, err = client.BearerToken(); err == nil && token != "" {
					return token
				}
			}
			if err != nil {
				log.Printf("serve: self-update: no configured GitHub credential for %s, trying GH_TOKEN: %v", source, err)
			}
		}
		if deps.Getenv == nil {
			return ""
		}
		return deps.Getenv("GH_TOKEN")
	}
}

// newSelfUpdateController builds the controller. It exists on a machine that
// follows no channel too: such a machine never polls, but a marker left from
// when it did is still verified before anything is admitted.
func newSelfUpdateController(cfg *config.Config, workspaceRoot string, sched selfUpdateScheduler, deps selfUpdateDeps) (*selfupdate.Controller, string, error) {
	if sched == nil {
		return nil, "", nil
	}
	channel := cfg.SelfUpdate.ResolvedChannel()
	stateDir, err := layout.PipelineStateDir(workspaceRoot)
	if err != nil {
		if channel == "" {
			// No state directory, so no marker, and no channel to write one.
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("self-update: %w", err)
	}
	editor := ""
	if p, err := deps.LookPath("code"); err == nil {
		editor = p
	} else if channel != "" {
		log.Printf("serve: self-update: no editor CLI (code) on PATH — the extension cannot be installed, so an update will not verify and will hold admission")
	}
	source := cfg.SelfUpdate.ResolvedSource()
	token := selfUpdateToken(deps, source)
	installer := deps.Installer
	if installer == nil {
		cli, err := selfUpdateCLI(deps)
		if err != nil {
			// Still verify: the installer refuses an empty path before it drains.
			log.Printf("serve: %v", err)
		}
		installer = selfupdate.ReleaseInstaller{
			CLIPath:   cli,
			EditorCLI: editor,
			Running:   deps.Version,
			Token:     token,
			Payloads: []selfupdate.PayloadPin{
				{Name: shippedfiles.OpenCodePlugin, SHA256: opencodeplugin.TreeSHA256},
				{Name: shippedfiles.PrePushHook, SHA256: prePushHookSHA256},
			},
		}
	}
	resolver := deps.Resolver
	if resolver == nil {
		resolver = selfupdate.GitHubResolver{Source: source, Token: token}
	}
	c := &selfupdate.Controller{
		Channel:              channel,
		Current:              deps.Version,
		Resolver:             resolver,
		Admission:            sched,
		Installer:            installer,
		Marker:               selfupdate.Marker{Path: filepath.Join(stateDir, selfUpdateMarkerName)},
		Restart:              deps.Restart,
		RaiseMismatch:        sched.RaiseSelfUpdateMismatch,
		ResolveMismatch:      sched.ResolveSelfUpdateMismatch,
		RaiseInstallFailed:   sched.RaiseSelfUpdateInstallFailed,
		ResolveInstallFailed: sched.ResolveSelfUpdateInstallFailed,
		StartAutonomous: func(ctx context.Context, repos []string) error {
			// First: autonomous.start's allowlist lived only in the old
			// process, and a fleet without it serves the whole manifest.
			if err := sched.RestoreRepoScope(repos); err != nil {
				return err
			}
			// Only Start: the fleet was dispatching before the restart (the
			// marker says so), and Run brings it up running. Resume is not
			// called — it would reset the cascade breaker, every failure
			// counter and any halt the operator has not answered.
			if err := sched.Start(ctx); err != nil && !errors.Is(err, orchestrator.ErrAlreadyRunning) {
				return err
			}
			return nil
		},
		Note: func(line string) { sched.NoteSupervisor(supervisorlog.KindUpdate, line) },
		Logf: log.Printf,
	}
	return c, editor, nil
}

// startSelfUpdate verifies a pending update, then polls the channel. The
// verification runs on every machine, before serve continues, so a build that
// does not verify holds admission before the editor can start anything. Only
// the polling is opt-in.
func startSelfUpdate(ctx context.Context, cfg *config.Config, workspaceRoot string, sched *orchestrator.AutonomousScheduler, client clientResolver) {
	if sched == nil || cfg == nil {
		return
	}
	deps := productionSelfUpdateDeps()
	deps.Client = client
	c, err := verifySelfUpdate(ctx, cfg, workspaceRoot, sched, deps)
	if err != nil {
		log.Printf("serve: %v — self-update disabled", err)
		return
	}
	if c == nil || c.Channel == "" {
		return
	}
	log.Printf("serve: following the %s channel of %s every %s", c.Channel, cfg.SelfUpdate.ResolvedSource(), cfg.SelfUpdate.ResolvedPollInterval())
	go c.Run(ctx, cfg.SelfUpdate.ResolvedPollInterval())
}

// verifySelfUpdate builds the controller and verifies a pending update against
// the installed CLI, the extension's bundled binary and the bundled skills.
func verifySelfUpdate(ctx context.Context, cfg *config.Config, workspaceRoot string, sched selfUpdateScheduler, deps selfUpdateDeps) (*selfupdate.Controller, error) {
	c, editor, err := newSelfUpdateController(cfg, workspaceRoot, sched, deps)
	if err != nil || c == nil {
		return nil, err
	}
	cli, err := selfUpdateCLI(deps)
	if err != nil {
		// Not a reason to skip verification: it fails on the missing CLI.
		log.Printf("serve: %v", err)
	}
	verifier := selfupdate.RunningVerifier{
		Running:        deps.Version,
		CLIPath:        cli,
		EditorCLI:      editor,
		RecordedBundle: deps.Bundle,
		SkillsOverride: deps.Getenv(skillrender.SkillsRootEnv),
		ShippedFiles:   deps.ShippedFiles,
	}
	// Before verifying, so the mismatch card's verb and an operator's Pause
	// reach the controller from the first request.
	sched.SetSelfUpdate(c)
	if _, err := c.VerifyPending(ctx, verifier); err != nil {
		log.Printf("serve: self-update verification failed, admission held: %v", err)
	}
	return c, nil
}

// selfUpdateCLI is the CLI this machine installs to and verifies: the
// nightgauge on PATH, else the running executable.
func selfUpdateCLI(deps selfUpdateDeps) (string, error) {
	if cli, err := deps.LookPath("nightgauge"); err == nil {
		return cli, nil
	}
	cli, err := deps.Exe()
	if err != nil {
		return "", fmt.Errorf("self-update: no CLI to install to: %w", err)
	}
	return cli, nil
}

func productionSelfUpdateDeps() selfUpdateDeps {
	home, homeErr := os.UserHomeDir()
	bundle := func() (string, error) {
		if homeErr != nil {
			return "", homeErr
		}
		return recordedExtensionBundle(home)
	}
	return selfUpdateDeps{
		Version:      effectiveVersion(),
		LookPath:     exec.LookPath,
		Exe:          os.Executable,
		Bundle:       bundle,
		Getenv:       os.Getenv,
		ShippedFiles: verifyShippedFiles,
		Restart: func(ctx context.Context, cliPath string) error {
			env := os.Environ()
			// The install just changed the editor's record. Without a record
			// nothing is repointed, and verification names what is stale.
			if dir, err := bundle(); err == nil {
				env = repointBundleEnv(env, dir)
			} else {
				log.Printf("serve: self-update: no recorded extension bundle to restart against: %v", err)
			}
			return reexec(ctx, cliPath, env)
		},
	}
}

// verifyShippedFiles is this build's check of the files shipped beside it:
// the loads that refuse a file whose digest it does not pin (#3383).
func verifyShippedFiles() error {
	if _, err := shippedfiles.LoadVerified(shippedfiles.OpenCodePlugin, shippedfiles.OpenCodePluginSource, opencodeplugin.TreeSHA256); err != nil {
		return err
	}
	_, err := shippedfiles.LoadVerified(shippedfiles.PrePushHook, shippedfiles.PrePushHookSource, prePushHookSHA256)
	return err
}

// recordedExtensionBundle is the extension directory VS Code records as
// installed, accepted only when its binary's signature verified. The scan's
// glob fallback is never accepted: a directory that happens to be on disk is
// not evidence of what is installed.
func recordedExtensionBundle(home string) (string, error) {
	scan := doctor.ScanVSCodeBundles(home)
	if !scan.RecordedUsed || scan.SelectedPath == "" {
		return "", fmt.Errorf("VS Code records no installed %s bundle with a usable, verified binary", selfupdate.ExtensionID)
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(scan.SelectedPath))), nil
}

// repointBundleEnv moves NIGHTGAUGE_BIN and NIGHTGAUGE_SKILLS_ROOT from an
// earlier extension bundle to bundle, so the restarted daemon and the stages
// it starts do not keep using the previous build's. A value outside the
// editor's nightgauge bundles is the operator's own and is left as it is.
func repointBundleEnv(environ []string, bundle string) []string {
	extensions := filepath.Dir(bundle)
	prefix := selfupdate.ExtensionID + "-"
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key, value, ok := strings.Cut(kv, "=")
		if ok && (key == "NIGHTGAUGE_BIN" || key == skillrender.SkillsRootEnv) && filepath.IsAbs(value) {
			if rel, err := filepath.Rel(extensions, value); err == nil {
				dir, inside, nested := strings.Cut(filepath.ToSlash(rel), "/")
				if nested && strings.HasPrefix(dir, prefix) {
					kv = key + "=" + filepath.Join(bundle, filepath.FromSlash(inside))
				}
			}
		}
		out = append(out, kv)
	}
	return out
}
