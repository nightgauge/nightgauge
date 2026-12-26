package config

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/github"
)

// PRConfig is the subset of the pr: block the Go scheduler reads (#2504).
//
//	pr:
//	  auto_fix_max_attempts: 2
//	  ci_check_timeout: 600 # seconds
type PRConfig struct {
	// AutoFixMaxAttempts bounds how many times pr-merge hands a CI failure to
	// the LLM fixer before the stage fails. 0/absent → DefaultAutoFixMaxAttempts.
	AutoFixMaxAttempts int `yaml:"auto_fix_max_attempts,omitempty" json:"autoFixMaxAttempts,omitempty"`
	// CICheckTimeout is the CI-wait budget per attempt, in seconds.
	// 0/absent → the deterministic runner's built-in budget.
	CICheckTimeout int `yaml:"ci_check_timeout,omitempty" json:"ciCheckTimeout,omitempty"`
}

// DefaultAutoFixMaxAttempts is pr.auto_fix_max_attempts when unset.
const DefaultAutoFixMaxAttempts = 2

// ResolveAutoFixMaxAttempts returns NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS, then
// pr.auto_fix_max_attempts, then DefaultAutoFixMaxAttempts. Non-positive
// values are ignored. Safe on a nil receiver.
func (p *PRConfig) ResolveAutoFixMaxAttempts() int {
	if n := positiveEnvInt("NIGHTGAUGE_PR_AUTO_FIX_MAX_ATTEMPTS"); n > 0 {
		return n
	}
	if p != nil && p.AutoFixMaxAttempts > 0 {
		return p.AutoFixMaxAttempts
	}
	return DefaultAutoFixMaxAttempts
}

// ResolveCICheckTimeout returns NIGHTGAUGE_PR_CI_CHECK_TIMEOUT, then
// pr.ci_check_timeout, as a duration (both in seconds). It returns 0 when
// neither is set, meaning "keep the runner's built-in budget". Safe on a nil
// receiver.
func (p *PRConfig) ResolveCICheckTimeout() time.Duration {
	if n := positiveEnvInt("NIGHTGAUGE_PR_CI_CHECK_TIMEOUT"); n > 0 {
		return time.Duration(n) * time.Second
	}
	if p != nil && p.CICheckTimeout > 0 {
		return time.Duration(p.CICheckTimeout) * time.Second
	}
	return 0
}

// DefaultPRMergeCIWait is the floor of an ordinary pr-merge CI wait.
const DefaultPRMergeCIWait = 20 * time.Minute

// ResolvePRMergeCIWait is the budget for one pr-merge CI wait: the largest of
// the merge-queue wait plus ten minutes, DefaultPRMergeCIWait and
// pr.ci_check_timeout. The pr-merge verb and the branch-out-of-date recovery
// both use it, so a head updated during recovery waits as long as a fresh push
// does (#2980). Safe on a nil receiver.
func (c *Config) ResolvePRMergeCIWait() time.Duration {
	var pipeline *PipelineConfig
	var pr *PRConfig
	if c != nil {
		pipeline, pr = c.Pipeline, c.PR
	}
	wait := pipeline.ResolveMergeQueueWaitTimeout() + 10*time.Minute
	if wait < DefaultPRMergeCIWait {
		wait = DefaultPRMergeCIWait
	}
	if ci := pr.ResolveCICheckTimeout(); ci > wait {
		wait = ci
	}
	return wait
}

// PRMergeTimeoutMargin is the slack the pr-merge verb's default --timeout
// keeps above its phase budget.
const PRMergeTimeoutMargin = 10 * time.Minute

// Merge-queue infrastructure retries (#3198): after a merge-group removal
// whose failing job stopped while preparing its environment, pr-merge
// re-enqueues the PR up to MergeQueueInfraRetries times, waiting
// MergeQueueInfraRetryDelay before each, so a short upstream outage has passed
// when the merge group is rebuilt.
const (
	MergeQueueInfraRetries    = 2
	MergeQueueInfraRetryDelay = 5 * time.Minute
)

// MergeQueueBaseFailureLookback is how far back pr-merge looks for other
// completed runs of the same workflow when a merge-group job fails in one of
// the repository's own checks (#3979). A run in this window that failed in the
// same job and step, as a default-branch push or another PR's merge group,
// makes the removal a base failure the PR did not cause.
const MergeQueueBaseFailureLookback = 24 * time.Hour

// ResolvePRMergeTimeout is the pr-merge verb's default CLI timeout. One Run
// may spend github.MergeSettlePasses (P) CI waits and P+1 mergeability waits
// (#3063), and github.MaxBranchUpdates (U) branch updates, each adding one CI
// wait and three mergeability-sized waits (#4362), so the budget is
//
//	(P+U) x ciWait + (P+3U+1) x mergeabilityWait + queueWait
//	  + MergeQueueInfraRetries x (retryDelay + queueWait) + margin
//
// where ciWait is pr.ci_check_timeout, else github.DefaultCIPollInterval x
// DefaultCIPollMax, as the runner sizes it; the retry term is #3198 and the
// margin PRMergeTimeoutMargin (#2835). The default is
// 6 x 15m + 13 x 2m06s + 90m + 2 x (5m + 90m) + 10m = 407m18s. Safe on a nil
// receiver.
func (c *Config) ResolvePRMergeTimeout() time.Duration {
	var pipeline *PipelineConfig
	var pr *PRConfig
	if c != nil {
		pipeline, pr = c.Pipeline, c.PR
	}
	ciWait := pr.ResolveCICheckTimeout()
	if ciWait <= 0 {
		ciWait = github.DefaultCIPollInterval * github.DefaultCIPollMax
	}
	queueWait := pipeline.ResolveMergeQueueWaitTimeout()
	retries := time.Duration(MergeQueueInfraRetries) * (MergeQueueInfraRetryDelay + queueWait)
	passes := time.Duration(github.MergeSettlePasses)
	updates := time.Duration(github.MaxBranchUpdates)
	return (passes+updates)*ciWait + (passes+github.MergeabilityWaitsPerUpdate*updates+1)*github.MergeabilityWaitBudget() + queueWait + retries + PRMergeTimeoutMargin
}

func positiveEnvInt(key string) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
