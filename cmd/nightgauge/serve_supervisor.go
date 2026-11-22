package main

// Supervisor opt-ins for serve (#3477): the Dependabot supervisor's forge and
// the judgment stage's provider.

import (
	"log"

	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
)

// configureSupervisor installs the machine-tier supervisor opt-ins on the
// scheduler (#3477): the Dependabot supervisor's forge and the judgment stage.
func configureSupervisor(sched *orchestrator.AutonomousScheduler, cfg *config.Config, client *gh.Client, workspaceRoot string) {
	if sched == nil || cfg == nil {
		return
	}
	if cfg.Supervisor.DependabotEnabled() && client != nil {
		sched.SetDependabotForge(orchestrator.GitHubDependabotForge{Client: client})
	}
	if cfg.Supervisor.JudgmentEnabled() {
		p, err := newJudgmentProvider(cfg, workspaceRoot)
		if err != nil {
			log.Printf("serve: judgment stage disabled — %v", err)
			return
		}
		sched.SetJudgment(p)
	}
}
