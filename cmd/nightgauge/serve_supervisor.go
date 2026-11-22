package main

// Supervisor wiring for serve (#3477): the supervisor log, the Dependabot
// supervisor's forge and the judgment stage's provider.

import (
	"log"
	"os"

	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// configureSupervisor installs the supervisor log and the machine-tier
// opt-ins on the scheduler (#3477): the Dependabot supervisor's forge and the
// judgment stage.
func configureSupervisor(sched *orchestrator.AutonomousScheduler, cfg *config.Config, client *gh.Client, workspaceRoot string) {
	if sched == nil || cfg == nil {
		return
	}
	if home, err := os.UserHomeDir(); err == nil {
		sched.SetSupervisorLog(supervisorlog.New(home))
	} else {
		log.Printf("serve: supervisor log disabled — %v", err)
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
