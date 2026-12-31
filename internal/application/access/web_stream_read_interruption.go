package access

import (
	"context"
	"errors"
	"time"
)

// A private result records a failed read, never an authorization success. Only
// stream authorization creates it; other Web access APIs keep their opaque
// errors. The publisher must independently prove its own unwritten hard limit.
type streamReadInterruption struct {
	cause      error
	finishedAt time.Time
}

type observedProofRead struct {
	cause error
	at    time.Time
}

func (e *observedProofRead) Error() string { return e.cause.Error() }
func (e *observedProofRead) Unwrap() error { return e.cause }

var errUnobservedProofRead = errors.New("proof read interruption origin unconfirmed")

type unobservedProofRead struct{ cause error }

func (e *unobservedProofRead) Error() string { return e.cause.Error() }
func (e *unobservedProofRead) Unwrap() []error {
	return []error{e.cause, errUnobservedProofRead}
}

// ObserveStreamProofReadError binds a pure dependency interruption before any
// synchronous diagnostic or cleanup. Existing lower-level observations win.
// It grants no authorization and preserves every non-context error unchanged.
func ObserveStreamProofReadError(err error) error {
	if err == nil {
		return nil
	}
	at := time.Now()
	if !pureReadInterruption(err) {
		return err
	}
	if cause, _ := StreamReadInterruptionCause(err); cause != nil {
		return err
	}
	if containsObservedProofRead(err) {
		return RequireStreamProofReadObservation(err)
	}
	return &observedProofRead{cause: err, at: at}
}

// RequireStreamProofReadObservation fails closed when a native read's error
// has no observation at its actual driver interruption boundary. In particular
// an uninstrumented Rows.Err or binding precheck cannot borrow later log time.
func RequireStreamProofReadObservation(err error) error {
	if pureReadInterruption(err) {
		if cause, _ := StreamReadInterruptionCause(err); cause == nil {
			return &unobservedProofRead{cause: err}
		}
	}
	return err
}

func containsObservedProofRead(err error) bool {
	if _, ok := err.(*observedProofRead); ok {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			if containsObservedProofRead(cause) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return containsObservedProofRead(e.Unwrap())
	}
	return false
}

func (*streamReadInterruption) Error() string        { return "stream proof read interrupted" }
func (e *streamReadInterruption) Unwrap() error      { return e.cause }
func (*streamReadInterruption) Is(target error) bool { return target == ErrForbidden }

func (d proofDiagnostics) readError(err error) error {
	at := time.Now()
	if cause, observed := StreamReadInterruptionCause(err); cause != nil {
		at = observed
	} else if containsObservedProofRead(err) {
		err = RequireStreamProofReadObservation(err)
	}
	if d.preserveReadCause && pureReadInterruption(err) &&
		(d.notFound == nil || !d.notFound(err)) {
		return &streamReadInterruption{cause: err, finishedAt: at}
	}
	return opaqueWebAccessError(err)
}

// These sites historically mapped every query error to Forbidden, including
// Unauthorized and NotFound. Preserve that contract outside the marked case.
func (d proofDiagnostics) lookupError(err error) error {
	at := time.Now()
	if cause, observed := StreamReadInterruptionCause(err); cause != nil {
		at = observed
	} else if containsObservedProofRead(err) {
		err = RequireStreamProofReadObservation(err)
	}
	if d.preserveReadCause && pureReadInterruption(err) &&
		(d.notFound == nil || !d.notFound(err)) {
		return &streamReadInterruption{cause: err, finishedAt: at}
	}
	return ErrForbidden
}

func pureReadInterruption(err error) bool {
	if err == nil || IsWebKnowledgeAuthorizationDenial(err) || errors.Is(err, ErrNotFound) {
		return false
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !pureReadInterruption(cause) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return pureReadInterruption(e.Unwrap())
	default:
		// Is(DeadlineExceeded) alone cannot turn an unknown error into proof
		// of an interrupted query. Every leaf must be a real context error.
		return false
	}
}

// IsStreamReadInterruption recognizes only pure server-marked read results.
// Mixed denials, unknown cleanup results and bare downstream timeouts fail it.
func IsStreamReadInterruption(err error) bool {
	cause, _ := StreamReadInterruptionCause(err)
	return cause != nil
}

// StreamReadInterruptionCause exposes a pure marked read's actual cause to
// the server publisher. Ordinary callers still receive the opaque Forbidden
// contract. The return time is captured before diagnostics can block. Only
// independent same-frame deadline provenance can specialize it.
func StreamReadInterruptionCause(err error) (error, time.Time) {
	if result, ok := err.(*observedProofRead); ok {
		if pureReadInterruption(result.cause) {
			return result.cause, result.at
		}
		return nil, time.Time{}
	}
	if result, ok := err.(*streamReadInterruption); ok {
		if pureReadInterruption(result.cause) {
			return result.cause, result.finishedAt
		}
		return nil, time.Time{}
	}
	// A wrapper's own refusal must not disappear when removing our opaque
	// access projection. Standard formatting/join wrappers have no Is method.
	if declared, ok := err.(interface{ Is(error) bool }); ok &&
		(declared.Is(ErrForbidden) || declared.Is(ErrUnauthorized) || declared.Is(ErrNotFound)) {
		return nil, time.Time{}
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		if len(causes) == 0 {
			return nil, time.Time{}
		}
		var reads []error
		var first time.Time
		for _, cause := range causes {
			read, at := StreamReadInterruptionCause(cause)
			if read == nil {
				return nil, time.Time{}
			}
			if first.IsZero() || at.Before(first) {
				first = at
			}
			reads = append(reads, read)
		}
		return errors.Join(reads...), first
	case interface{ Unwrap() error }:
		return StreamReadInterruptionCause(e.Unwrap())
	default:
		return nil, time.Time{}
	}
}
