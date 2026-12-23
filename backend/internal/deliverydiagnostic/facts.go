package deliverydiagnostic

import (
	"errors"
	"regexp"
	"syscall"
)

// Safe validates each fact independently. Unknown labels never erase known
// facts, and at most one explicitly secondary cleanup failure is retained.
func (facts Facts) Safe() Facts {
	cleanup := facts.Cleanup
	facts = facts.safeCause()
	if cleanup != nil {
		safe := cleanup.safeCause()
		if safe != (Facts{}) {
			if safe.Reason == "" {
				safe.Reason = ReasonUnknown
			}
			facts.Cleanup = &safe
		}
	}
	return facts
}

func safeCode(code, minCode, maxCode int) int {
	if code < minCode || code > maxCode {
		return 0
	}
	return code
}

// A duration and its measurement basis are a single fact. Copy the value so
// the safe result cannot be changed through the producer's pointer.
func safeDuration(ms *int, basis DurationBasis) (*int, DurationBasis) {
	if !validDuration(ms, basis) {
		return nil, ""
	}
	value := *ms
	return &value, basis
}

func validDuration(ms *int, basis DurationBasis) bool {
	return ms != nil && *ms >= DurationMSMin && *ms <= DurationMSMax && basis.safe() != ""
}

var sqlStatePattern = regexp.MustCompile(SQLStatePattern)

// SafeSQLState accepts only the fixed five-character SQLSTATE format.
func SafeSQLState(code string) string {
	if !sqlStatePattern.MatchString(code) {
		return ""
	}
	return code
}

// OSCodeOf extracts a bounded numeric errno, without platform error messages.
func OSCodeOf(err error) int {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		errno = statusErrno(err)
	}
	if errno >= OSCodeMin && errno <= OSCodeMax {
		return int(errno)
	}
	return 0
}

type diagnosedError struct {
	error
	facts Facts
}

func (err diagnosedError) Unwrap() error { return err.error }

// WithFacts attaches facts at the failure site without changing error text or
// unwrapping. An absent reason leaves reason classification to the boundary.
func WithFacts(err error, facts Facts) error {
	if err == nil {
		return nil
	}
	return diagnosedError{error: err, facts: facts.safeCause()}
}

// FactsOf extracts explicit annotations, not arbitrary fields of an error.
// Inner annotations win; an outer annotation can add missing context.
func FactsOf(err error) Facts {
	err, _ = SplitCleanup(err)
	var marker diagnosedError
	if !errors.As(err, &marker) {
		return Facts{}
	}
	inner := FactsOf(marker.error)
	inner.FillMissing(marker.facts)
	return inner
}

// FillMissing adds context without overwriting already confirmed facts.
func (facts *Facts) FillMissing(other Facts) {
	if facts.Reason == "" {
		facts.Reason = other.Reason
	}
	if facts.Stage == "" {
		facts.Stage = other.Stage
	}
	if facts.Action == "" {
		facts.Action = other.Action
	}
	if facts.Role == "" {
		facts.Role = other.Role
	}
	if facts.HTTPStatus == 0 {
		facts.HTTPStatus = other.HTTPStatus
	}
	if facts.DatabaseAction == "" {
		facts.DatabaseAction = other.DatabaseAction
	}
	if facts.SQLState == "" {
		facts.SQLState = other.SQLState
	}
	if facts.OSCode == 0 {
		facts.OSCode = other.OSCode
	}
	if facts.Impact == "" {
		facts.Impact = other.Impact
	}
	if facts.RetryCondition == "" {
		facts.RetryCondition = other.RetryCondition
	}
	if facts.NextStep == "" {
		facts.NextStep = other.NextStep
	}
	if !validDuration(facts.DurationMS, facts.DurationBasis) {
		facts.DurationMS, facts.DurationBasis = safeDuration(other.DurationMS, other.DurationBasis)
	}
}

type cleanupError struct {
	error
	primary error
	cleanup error
}

func (err cleanupError) Unwrap() []error { return []error{err.primary, err.cleanup} }

// WithCleanup keeps both causes visible to the caller's control decisions.
// It identifies cleanup as secondary only for diagnostics. As with errors.Join,
// a single non-nil cause is still wrapped.
func WithCleanup(primary, cleanup error) error {
	joined := errors.Join(primary, cleanup)
	if primary == nil || cleanup == nil {
		return joined
	}
	return cleanupError{error: joined, primary: primary, cleanup: cleanup}
}

// SplitCleanup separates an explicitly marked cleanup failure. Arbitrary
// joined errors are not presumed to have ordered primary/secondary semantics.
func SplitCleanup(err error) (primary, cleanup error) {
	switch typed := err.(type) {
	case cleanupError:
		return typed.primary, typed.cleanup
	case diagnosedError:
		if primary, cleanup := SplitCleanup(typed.error); cleanup != nil {
			return WithFacts(primary, typed.facts), cleanup
		}
	case interface{ Unwrap() error }:
		if primary, cleanup := SplitCleanup(typed.Unwrap()); cleanup != nil {
			return primary, cleanup
		}
	case interface{ Unwrap() []error }:
		if causes := typed.Unwrap(); len(causes) == 1 {
			if primary, cleanup := SplitCleanup(causes[0]); cleanup != nil {
				return primary, cleanup
			}
		}
	}
	return err, nil
}
