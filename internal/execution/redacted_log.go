package execution

import (
	"bytes"
	"io"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
)

// adapterSecrets are the values the adapter wants removed from its child's
// output (ADR-022 § 22), for a child with the environment env. An adapter that
// hands its child secrets through the environment names those variables through
// the optional RedactedEnv hook. One with a secret that is never an environment
// variable (an endpoint's base_url, #1678) names the value itself through the
// optional RedactedLiterals hook.
func adapterSecrets(runner adapters.SkillRunner, opts adapters.RunOptions, env []string) []redactSecret {
	var secrets []redactSecret
	if r, ok := runner.(interface {
		RedactedEnv(adapters.RunOptions) []string
	}); ok {
		secrets = append(secrets, collectEnvSecrets(env, r.RedactedEnv(opts))...)
	}
	if r, ok := runner.(interface {
		RedactedLiterals(adapters.RunOptions) []string
	}); ok {
		secrets = append(secrets, collectLiteralSecrets(r.RedactedLiterals(opts))...)
	}
	return secrets
}

// RedactedLog writes an OpenCode child's output to a log with the redaction the
// manager applies to a stage's (openCodeOutputRedactor). It holds back an
// unfinished line, because a secret can span two writes, so the caller calls
// Flush once the child has ended. One goroutine may write to it.
type RedactedLog struct {
	w       io.Writer
	redact  func([]byte) []byte
	pending []byte
}

// NewRedactedLog returns the log for one spawn of runner with opts and env.
func NewRedactedLog(w io.Writer, runner adapters.SkillRunner, opts adapters.RunOptions, env []string) *RedactedLog {
	return &RedactedLog{w: w, redact: openCodeOutputRedactor(buildValueRedactor(adapterSecrets(runner, opts, env)))}
}

func (l *RedactedLog) Write(p []byte) (int, error) {
	l.pending = append(l.pending, p...)
	for {
		i := bytes.IndexByte(l.pending, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := append(l.redact(l.pending[:i]), '\n')
		l.pending = l.pending[i+1:]
		if _, err := l.w.Write(line); err != nil {
			return 0, err
		}
	}
}

// Flush writes the last line of an output that does not end in a newline.
func (l *RedactedLog) Flush() error {
	if len(l.pending) == 0 {
		return nil
	}
	_, err := l.w.Write(l.redact(l.pending))
	l.pending = nil
	return err
}
