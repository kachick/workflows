package leakcheck

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

type mockChecker struct {
	checkFunc func(ctx context.Context, input string) error
}

func (m *mockChecker) Check(ctx context.Context, input string) error {
	return m.checkFunc(ctx, input)
}

func TestCheckMultiple(t *testing.T) {
	ctx := context.Background()

	t.Run("passes all clean inputs", func(t *testing.T) {
		called := 0
		mock := &mockChecker{
			checkFunc: func(ctx context.Context, input string) error {
				called++
				return nil
			},
		}

		err := CheckMultiple(ctx, mock, "clean title", "clean body", "clean diff")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called != 3 {
			t.Fatalf("expected 3 calls, got %d", called)
		}
	})

	t.Run("stops on first leak error", func(t *testing.T) {
		called := 0
		mock := &mockChecker{
			checkFunc: func(ctx context.Context, input string) error {
				called++
				if input == "leaky" {
					return ErrLeakDetected
				}
				return nil
			},
		}

		err := CheckMultiple(ctx, mock, "clean", "leaky", "never reached")
		if !errors.Is(err, ErrLeakDetected) {
			t.Fatalf("expected ErrLeakDetected, got %v", err)
		}
		if called != 2 {
			t.Fatalf("expected 2 calls, got %d", called)
		}
	})

	t.Run("rejects nil checker", func(t *testing.T) {
		if err := CheckMultiple(ctx, nil, "text"); err == nil {
			t.Fatal("expected error for nil checker, got nil")
		}
	})
}

func TestBetterleaksCheckerEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("empty or whitespace input skips scanner", func(t *testing.T) {
		checker := &BetterleaksChecker{Command: "nonexistent-betterleaks-binary"}
		if err := checker.Check(ctx, "   \n\t  "); err != nil {
			t.Fatalf("expected nil for whitespace input, got %v", err)
		}
	})

	t.Run("missing binary returns ErrScannerNotFound", func(t *testing.T) {
		checker := &BetterleaksChecker{Command: "nonexistent-betterleaks-binary-xyz"}
		err := checker.Check(ctx, "some content")
		if !errors.Is(err, ErrScannerNotFound) {
			t.Fatalf("expected ErrScannerNotFound, got %v", err)
		}
	})
}

func TestBetterleaksChecker(t *testing.T) {
	if _, err := exec.LookPath("betterleaks"); err != nil {
		t.Skip("betterleaks executable not found in PATH")
	}

	ctx := context.Background()
	checker := &BetterleaksChecker{}

	t.Run("clean text passes", func(t *testing.T) {
		err := checker.Check(ctx, "Bump flake.lock and related dependencies")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("detects secret pattern and redacts value from error", func(t *testing.T) {
		// Ensure inherited provider env vars do not trigger network calls.
		t.Setenv("BETTERLEAKS_VALIDATE", "true")
		t.Setenv("BETTERLEAKS_ANALYZE", "true")

		// Use dummy GitHub PAT pattern documented in upstream docs
		rawSecret := "ghp_aB3dE5fG7hI9jK1mN3pQ5rS7tU9vW1xY3zA5"
		dummyToken := "GITHUB_TOKEN=" + rawSecret
		err := checker.Check(ctx, dummyToken)
		if err == nil {
			t.Fatal("expected error for detected secret, got nil")
		}
		if !errors.Is(err, ErrLeakDetected) {
			t.Fatalf("expected ErrLeakDetected, got: %v", err)
		}
		if strings.Contains(err.Error(), rawSecret) {
			t.Errorf("error message must redact raw secret, got: %v", err)
		}
	})
}
