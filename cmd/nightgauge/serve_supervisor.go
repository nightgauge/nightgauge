package main

// Supervisor wiring for serve (#3477): the supervisor log, the Dependabot
// supervisor's forge and the judgment stage's provider.

import (
	"log"
	"os"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
)

// configureSupervisor installs the supervisor log and the machine-tier
// opt-ins on the scheduler (#3477): the Dependabot supervisor's forge and the
// judgment stage. client resolves each repository's own identity.
func configureSupervisor(sched *orchestrator.AutonomousScheduler, cfg *config.Config, client clientResolver, workspaceRoot string) {
	if sched == nil || cfg == nil {
		return
	}
	if home, err := os.UserHomeDir(); err == nil {
		sched.SetSupervisorLog(supervisorlog.New(home))
	} else {
		log.Printf("serve: supervisor log disabled — %v", err)
	}
	if cfg.Supervisor.DependabotEnabled() && client != nil {
		sched.SetDependabotForge(orchestrator.GitHubDependabotForge{Resolve: client})
	}
	if cfg.Supervisor.JudgmentEnabled() {
		p, err := newJudgmentProvider(cfg, workspaceRoot)
		if err != nil {
			log.Printf("serve: judgment stage disabled — %v", err)
			return
		}
		sched.SetDefectFiler(judgmentDefectFiler{client: client})
		sched.SetJudgment(p)
	}
}
