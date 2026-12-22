package pcs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIsResourceStarted(t *testing.T) {
	tests := []struct {
		name        string
		stdout      string
		stderr      string
		execErr     error
		wantStarted bool
		wantErr     bool
	}{
		{
			name:        "started returns true",
			stdout:      "True\n",
			wantStarted: true,
		},
		{
			name:        "predicate false with non-zero exit returns false without error",
			stdout:      "False\n",
			execErr:     errors.New("exit status 2"),
			wantStarted: false,
		},
		{
			name:        "unexpected zero-exit output returns false without error",
			stdout:      "Unknown\n",
			wantStarted: false,
		},
		{
			name:    "command failure returns error",
			stderr:  "Error: resource not found",
			execErr: errors.New("exit status 1"),
			wantErr: true,
		},
		{
			name:    "command failure redacts passwords in stdout and stderr",
			stdout:  "pcs stonith update password=supersecret",
			stderr:  "Error: fence_redfish --password anothersecret",
			execErr: errors.New("exit status 1"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotCmd string
			started, err := isResourceStarted(context.Background(), "node1_redfish", func(_ context.Context, cmd string) (string, string, error) {
				gotCmd = cmd
				return tt.stdout, tt.stderr, tt.execErr
			})
			if gotCmd != "/usr/sbin/pcs status query resource node1_redfish is-state started" {
				t.Fatalf("unexpected command: %q", gotCmd)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if err != nil && (strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "anothersecret")) {
				t.Fatalf("expected passwords to be redacted from error: %q", err.Error())
			}
			if started != tt.wantStarted {
				t.Fatalf("started = %v, want %v", started, tt.wantStarted)
			}
		})
	}
}

func TestWaitForResourceStarted(t *testing.T) {
	t.Run("succeeds after retries", func(t *testing.T) {
		calls := 0
		err := waitForResourceStarted(context.Background(), "node1_redfish", 5*time.Millisecond, time.Second, func(_ context.Context, _ string) (string, string, error) {
			calls++
			switch calls {
			case 1:
				return "False\n", "", errors.New("exit status 2")
			case 2:
				return "", "transient error", errors.New("exit status 1")
			default:
				return "True\n", "", nil
			}
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 3 {
			t.Fatalf("expected 3 calls, got %d", calls)
		}
	})

	t.Run("cancels stuck query when timeout expires", func(t *testing.T) {
		ctxCanceled := make(chan struct{})
		start := time.Now()
		err := waitForResourceStarted(context.Background(), "node1_redfish", 10*time.Millisecond, 50*time.Millisecond, func(ctx context.Context, _ string) (string, string, error) {
			<-ctx.Done()
			close(ctxCanceled)
			return "", "", ctx.Err()
		})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected timeout error, got nil")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded in error chain, got %v", err)
		}
		select {
		case <-ctxCanceled:
		default:
			t.Fatal("expected poll context to be canceled on timeout")
		}
		if elapsed > time.Second {
			t.Fatalf("took too long to cancel stuck query: %s", elapsed)
		}
	})

	t.Run("times out when resource stays not started", func(t *testing.T) {
		err := waitForResourceStarted(context.Background(), "node1_redfish", 5*time.Millisecond, 30*time.Millisecond, func(_ context.Context, _ string) (string, string, error) {
			return "False\n", "", errors.New("exit status 2")
		})
		if err == nil {
			t.Fatal("expected timeout error, got nil")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded in error chain, got %v", err)
		}
		if !strings.Contains(err.Error(), "not started yet") {
			t.Fatalf("expected last error context in %q", err.Error())
		}
	})

	t.Run("skips execution when parent context is already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		called := false
		err := waitForResourceStarted(ctx, "node1_redfish", 5*time.Millisecond, time.Second, func(_ context.Context, _ string) (string, string, error) {
			called = true
			return "True\n", "", nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if called {
			t.Fatal("expected execute not to be called when context is already canceled")
		}
	})

	t.Run("returns parent context error when canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		err := waitForResourceStarted(ctx, "node1_redfish", 5*time.Millisecond, time.Second, func(pollCtx context.Context, _ string) (string, string, error) {
			cancel()
			<-pollCtx.Done()
			return "", "", pollCtx.Err()
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}
