package access

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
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
// It grants no authorization or publication deadline provenance, and preserves
// every non-context error unchanged.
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

// ObserveStreamProofReadErrorContext retains the actual read context and its
// frame/phase cause before logging. A timestamp-only observation is diagnostic
// and cannot acquire the publication's cancellation source afterwards.
func ObserveStreamProofReadErrorContext(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	observed := event.ObservePublicationRead(ctx, err)
	if cause, _ := StreamReadInterruptionCause(err); cause != nil {
		return err
	}
	return ObserveStreamProofReadError(observed)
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
	cause, at := StreamReadInterruptionCause(err)
	if d.preserveReadCause && cause != nil && pureReadInterruption(err) &&
		(d.notFound == nil || !d.notFound(err)) {
		return &streamReadInterruption{cause: err, finishedAt: at}
	}
	return opaqueWebAccessError(err)
}

// These sites historically map every query error to Forbidden. Only an
// already observed read candidate retains its time; no return-time fallback.
func (d proofDiagnostics) lookupError(err error) error {
	cause, at := StreamReadInterruptionCause(err)
	if d.preserveReadCause && cause != nil && pureReadInterruption(err) &&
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

// IsStreamReadInterruption recognizes a pure observed read candidate. The
// publisher independently requires a driver fact bound to its frame and phase.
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
	if fact, at := event.PublicationReadFact(err); fact != nil {
		if pureReadInterruption(fact) {
			return fact, at
		}
		return nil, time.Time{}
	}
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
