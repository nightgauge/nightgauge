package main

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// maxSecretInput bounds what `auth license set` and `auth provider set` read
// from stdin.
const maxSecretInput = 16 << 10

// readSecretInput reads a secret from stdin: without echo at a terminal,
// otherwise the whole (bounded) stream. label names the secret in the prompt
// and in errors, which never quote the input.
func readSecretInput(cmd *cobra.Command, label string) (string, error) {
	in := cmd.InOrStdin()
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprintf(cmd.ErrOrStderr(), "Paste the %s, then press Enter: ", label)
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
		if err != nil {
			return "", fmt.Errorf("read %s: %w", label, err)
		}
		return string(b), nil
	}
	b, err := io.ReadAll(io.LimitReader(in, maxSecretInput+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", label, err)
	}
	if len(b) > maxSecretInput {
		return "", fmt.Errorf("stdin is too large to be a %s", label)
	}
	return string(b), nil
}
