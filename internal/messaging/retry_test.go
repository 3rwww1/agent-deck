package messaging

import (
	"testing"
	"time"
)

func TestRetryAt_FollowsTheScheduleFromTheFirstAttempt(t *testing.T) {
	first := t0
	for _, tc := range []struct {
		attempts int
		after    time.Duration
	}{
		{1, 30 * time.Second},
		{2, 90 * time.Second},
		{3, 3*time.Minute + 30*time.Second},
		{5, 15*time.Minute + 30*time.Second},
		{6, 25*time.Minute + 30*time.Second},
		{147, 23*time.Hour + 55*time.Minute + 30*time.Second},
	} {
		got, ok := RetryAt(tc.attempts, first)
		if !ok || !got.Equal(first.Add(tc.after)) {
			t.Errorf("RetryAt(%d) = %v, %v; want first + %v", tc.attempts, got, ok, tc.after)
		}
	}
	if got, ok := RetryAt(148, first); ok || !got.IsZero() {
		t.Fatalf("RetryAt(148) = %v, %v; want no retry past 24 hours", got, ok)
	}
}
