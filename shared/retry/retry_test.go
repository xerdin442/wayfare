package retry

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestWithBackoffSucceedsAfterRetries(t *testing.T) {
	cfg := &RetryConfig{MaxRetries: 3, InitialWait: 1 * time.Millisecond, MaxWait: 4 * time.Millisecond}
	var attempts int

	err := WithBackoff(context.Background(), cfg, func() error {
		attempts++
		if attempts < 3 {
			return errors.New("temporary failure")
		}
		return nil
	})

	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}

	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}
}

func TestWithBackoffReturnsContextError(t *testing.T) {
	cfg := &RetryConfig{MaxRetries: 3, InitialWait: 1 * time.Millisecond, MaxWait: 4 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := WithBackoff(ctx, cfg, func() error {
		return errors.New("boom")
	})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
}

func TestWithBackoffStopsOnPermanentError(t *testing.T) {
	cfg := &RetryConfig{MaxRetries: 3, InitialWait: time.Millisecond, MaxWait: time.Millisecond}
	cause := errors.New("malformed payload")
	var attempts int

	err := WithBackoff(context.Background(), cfg, func() error {
		attempts++
		return fmt.Errorf("handler: %w", Permanent(cause))
	})

	if attempts != 1 {
		t.Fatalf("expected a permanent error to stop after 1 attempt, got %d", attempts)
	}
	if !IsPermanent(err) || !errors.Is(err, cause) {
		t.Fatalf("expected the permanent error to be returned with its cause, got %v", err)
	}
}

func TestPermanentNil(t *testing.T) {
	if Permanent(nil) != nil {
		t.Fatal("expected Permanent(nil) to be nil")
	}
	if IsPermanent(errors.New("transient")) {
		t.Fatal("expected an unmarked error not to be permanent")
	}
}
