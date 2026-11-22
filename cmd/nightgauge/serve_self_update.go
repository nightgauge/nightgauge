package main

// Self-update wiring for serve (#3477 Part A). internal/selfupdate owns the
// state machine; this file binds it to the scheduler, the attention store, the
// machine's CLI and editor, and a re-exec.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/selfupdate"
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
	Start(ctx context.Context) error
}

// selfUpdateDeps are the machine-specific inputs, injected for tests.
type selfUpdateDeps struct {
	Version   string
	LookPath  func(string) (string, error)
	Exe       func() (string, error)
	Restart   func(ctx context.Context, cliPath string) error
	Installer selfupdate.Installer // nil → selfupdate.ReleaseInstaller
	Resolver  selfupdate.Resolver  // nil → selfupdate.GitHubResolver
}

// newSelfUpdateController returns nil when the machine follows no channel.
func newSelfUpdateController(cfg *config.Config, workspaceRoot string, sched selfUpdateScheduler, deps selfUpdateDeps) (*selfupdate.Controller, string, error) {
	channel := cfg.SelfUpdate.ResolvedChannel()
	if channel == "" || sched == nil {
		return nil, "", nil
	}
	stateDir, err := layout.PipelineStateDir(workspaceRoot)
	if err != nil {
		return nil, "", fmt.Errorf("self-update: %w", err)
	}
	editor := ""
	if p, err := deps.LookPath("code"); err == nil {
		editor = p
	} else {
		log.Printf("serve: self-update: no editor CLI (code) on PATH — the extension is neither installed nor verified, only the CLI")
	}
	installer := deps.Installer
	if installer == nil {
		cli, err := deps.LookPath("nightgauge")
		if err != nil {
			if cli, err = deps.Exe(); err != nil {
				return nil, "", fmt.Errorf("self-update: no CLI to install to: %w", err)
			}
		}
		installer = selfupdate.ReleaseInstaller{CLIPath: cli, EditorCLI: editor}
	}
	resolver := deps.Resolver
	if resolver == nil {
		resolver = selfupdate.GitHubResolver{Source: cfg.SelfUpdate.ResolvedSource(), Token: os.Getenv("GH_TOKEN")}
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
		StartAutonomous: func(ctx context.Context) error {
			// Only Start: the fleet was dispatching before the restart (the
			// marker says so), and Run brings it up running. Resume is not
			// called — it would reset the cascade breaker, every failure
			// counter and any halt the operator has not answered.
			if err := sched.Start(ctx); err != nil && !errors.Is(err, orchestrator.ErrAlreadyRunning) {
				return err
			}
			return nil
		},
		Logf: log.Printf,
	}
	return c, editor, nil
}

// startSelfUpdate verifies a pending update, then polls the channel. It does
// nothing on a machine that follows no channel. The verification runs before
// serve continues, so a build that does not verify holds admission before the
// editor can start the autonomous loop.
func startSelfUpdate(ctx context.Context, cfg *config.Config, workspaceRoot string, sched *orchestrator.AutonomousScheduler) {
	if sched == nil || cfg == nil {
		return
	}
	c, editor, err := newSelfUpdateController(cfg, workspaceRoot, sched, selfUpdateDeps{
		Version: effectiveVersion(), LookPath: exec.LookPath, Exe: os.Executable, Restart: reexec,
	})
	if err != nil {
		log.Printf("serve: %v — self-update disabled", err)
		return
	}
	if c == nil {
		return
	}
	verifier := selfupdate.RunningVerifier{Running: effectiveVersion(), EditorCLI: editor}
	if _, err := c.VerifyPending(ctx, verifier); err != nil {
		log.Printf("serve: self-update verification failed, admission held: %v", err)
	}
	log.Printf("serve: following the %s channel of %s every %s", c.Channel, cfg.SelfUpdate.ResolvedSource(), cfg.SelfUpdate.ResolvedPollInterval())
	go c.Run(ctx, cfg.SelfUpdate.ResolvedPollInterval())
}
