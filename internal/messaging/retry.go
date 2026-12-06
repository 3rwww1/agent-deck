package messaging

import "time"

// RetryWindow is how long after the first attempt a refused push is still retried.
const RetryWindow = 24 * time.Hour

// RetryAt returns when the attempt after the given count runs, on the retry
// schedule counted from the first attempt, so a restarted daemon recomputes
// it from the stored row. It reports false once the window has passed.
func RetryAt(attempts int, first time.Time) (time.Time, bool) {
	var after time.Duration
	for i := 0; i < attempts; i++ {
		after += retryDelay(i)
	}
	if after > RetryWindow {
		return time.Time{}, false
	}
	return first.Add(after), true
}

// retryDelay is the wait after attempt i+1: 30 seconds doubling to 8 minutes, then 10 minutes.
func retryDelay(i int) time.Duration {
	if i < 5 {
		return 30 * time.Second << i
	}
	return 10 * time.Minute
}
