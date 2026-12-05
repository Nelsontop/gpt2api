package bootstrap

import (
	"errors"
	"testing"
	"time"
)

func TestRetryConnectSucceedsImmediately(t *testing.T) {
	calls := 0
	err := retryConnect("test", time.Second, func() error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("want nil, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("want 1 call, got %d", calls)
	}
}

func TestRetryConnectSucceedsAfterRetries(t *testing.T) {
	calls := 0
	err := retryConnect("test", 5*time.Second, func() error {
		calls++
		if calls < 3 {
			return errors.New("not ready")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("want nil, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("want 3 calls, got %d", calls)
	}
}

func TestRetryConnectTimesOut(t *testing.T) {
	calls := 0
	err := retryConnect("test", 200*time.Millisecond, func() error {
		calls++
		return errors.New("down")
	})
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if calls < 2 {
		t.Fatalf("want >=2 attempts, got %d", calls)
	}
}
