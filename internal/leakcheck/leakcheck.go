package leakcheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

var (
	ErrLeakDetected    = errors.New("potential secret leak detected")
	ErrScannerNotFound = errors.New("betterleaks executable not found in PATH")
)

type Checker interface {
	Check(ctx context.Context, input string) error
}

type BetterleaksChecker struct {
	// Command allows specifying executable name or path (defaults to "betterleaks")
	Command string
}

// sanitizeEnv strips all BETTERLEAKS_* environment overrides (config, ignore file,
// HMAC key, provider flags) so pre-flight scans always run with embedded default rules
// and never fail on caller-supplied environment settings such as an empty HMAC key.
func sanitizeEnv(env []string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "BETTERLEAKS_") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func (c *BetterleaksChecker) Check(ctx context.Context, input string) error {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil
	}

	bin := c.Command
	if bin == "" {
		bin = "betterleaks"
	}

	execPath, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrScannerNotFound, bin)
	}

	// Pass --no-allow-signatures so input text containing betterleaks:allow or gitleaks:allow
	// markers cannot bypass pre-flight leak checks.
	// Pass --validate=false and --analyze=false to guarantee detection-only scanning without
	// provider network requests, and --redact so error logs never print raw secret values.
	cmd := exec.CommandContext(ctx, execPath, "stdin", "--no-banner", "--no-allow-signatures", "--validate=false", "--analyze=false", "--redact")
	cmd.Env = sanitizeEnv(os.Environ())
	cmd.Stdin = strings.NewReader(input)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return fmt.Errorf("%w: %s", ErrLeakDetected, strings.TrimSpace(out.String()))
		}
		return fmt.Errorf("failed to run betterleaks: %w (%s)", err, strings.TrimSpace(out.String()))
	}

	return nil
}

func CheckMultiple(ctx context.Context, checker Checker, texts ...string) error {
	if checker == nil {
		return errors.New("leak checker must not be nil")
	}
	for _, text := range texts {
		if err := checker.Check(ctx, text); err != nil {
			return err
		}
	}
	return nil
}
