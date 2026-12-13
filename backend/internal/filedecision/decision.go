// Package filedecision describes file-action outcomes independently of
// diagnostics and job scheduling.
package filedecision

// Kind is a file-action disposition. Its zero value means unknown.
type Kind uint8

const (
	// Wait means work is handed off or waiting for a resource.
	Wait Kind = iota + 1
	// TemporaryFailure means the action encountered a transient failure.
	TemporaryFailure
	// RefusedBeforeMutation means a deterministic condition prevented mutation.
	RefusedBeforeMutation
	// RecoveryRequired means a possible mutation must be reconciled, not replayed.
	RecoveryRequired
	// CompletedCleanupOutstanding means the result is complete but cleanup failed.
	CompletedCleanupOutstanding
)

type decisionError struct {
	cause error
	kind  Kind
}

func (err *decisionError) Error() string { return err.cause.Error() }
func (err *decisionError) Unwrap() error { return err.cause }

// WithKind attaches a decision without changing the message or hiding the cause.
// A nil error or zero kind is returned unchanged.
func WithKind(err error, kind Kind) error {
	if err == nil || kind == 0 {
		return err
	}
	return &decisionError{cause: err, kind: kind}
}

// KindOf returns the outermost explicit decision on the primary error chain.
// By convention a joined error lists its primary cause first; secondary errors
// (including cleanup) never decide the disposition of the primary action.
func KindOf(err error) Kind {
	return KindBefore(err, nil)
}

// KindBefore is like KindOf, but stops before inspecting or unwrapping an
// error matched by the boundary. A nil boundary does not stop the search.
func KindBefore(err error, boundary func(error) bool) Kind {
	for err != nil {
		if boundary != nil && boundary(err) {
			return 0
		}
		switch cause := err.(type) {
		case *decisionError:
			return cause.kind
		case interface{ Unwrap() []error }:
			causes := cause.Unwrap()
			if len(causes) == 0 {
				return 0
			}
			err = causes[0]
		case interface{ Unwrap() error }:
			err = cause.Unwrap()
		default:
			return 0
		}
	}
	return 0
}
