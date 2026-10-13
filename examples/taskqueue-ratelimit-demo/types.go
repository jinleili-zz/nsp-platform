package ratelimitdemo

import (
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
)

// Queue names follow the service:action convention.
const (
	RateLimitQueue = "ratelimit:jobs"
)

// Task type constant.
const (
	TaskTypeJob = "ratelimit:job"
)

// JobPayload is the business payload of a rate-limit demo task.
type JobPayload struct {
	Seq int `json:"seq"`
}

// RateLimitError is returned by the handler when the downstream is currently
// unavailable / rate limited. It carries the suggested retry interval, which
// the RetryDelayFunc extracts to schedule the next attempt precisely.
//
// This mirrors the pattern from the asynq "Rate Limiting" wiki.
type RateLimitError struct {
	RetryIn time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limited (retry in %v)", e.RetryIn)
}

// IsRateLimitError reports whether err is a *RateLimitError.
func IsRateLimitError(err error) bool {
	var target *RateLimitError
	return errors.As(err, &target)
}

// RetryDelay is wired into ConsumerConfig.RetryDelayFunc. For rate-limit errors
// it returns the embedded RetryIn; for any other error it falls back to asynq's
// default exponential backoff.
func RetryDelay(n int, err error, t *asynq.Task) time.Duration {
	var rateLimitErr *RateLimitError
	if errors.As(err, &rateLimitErr) {
		return rateLimitErr.RetryIn
	}
	return asynq.DefaultRetryDelayFunc(n, err, t)
}
