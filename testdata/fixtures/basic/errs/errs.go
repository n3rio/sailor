// Package errs holds several error types with an Error method each.
// CASE: same method name on many types in one package. A name-matching
// indexer links every caller of err.Error() to all of these.
package errs

// PermanentError is never retried.
type PermanentError struct{ Msg string }

func (e *PermanentError) Error() string { return "permanent: " + e.Msg }

// RetryableError may succeed on retry.
type RetryableError struct{ Msg string }

func (e *RetryableError) Error() string { return "retryable: " + e.Msg }

// ThrottleError means the upstream rate-limited us.
type ThrottleError struct{ Msg string }

func (e ThrottleError) Error() string { return "throttled: " + e.Msg }

// Permanent wraps msg in a PermanentError.
func Permanent(msg string) error { return &PermanentError{Msg: msg} }
