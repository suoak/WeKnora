package event

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
)

// This private fact is captured before the underlying read's Trace/logger.
// Neither a later access wrapper nor caller-supplied timestamps can create it.
type publicationReadObservation struct {
	frame     *publicationFrame
	cause     error
	at        time.Time
	winner    error
	readCause error
}

func (e *publicationReadObservation) Error() string { return e.cause.Error() }
func (e *publicationReadObservation) Unwrap() error { return e.cause }

// ObservePublicationRead records an interrupted read on this exact server
// frame and phase before diagnostics. It is a failure fact, never permission
// to publish. An independently cancelled child retains its own cause.
func ObservePublicationRead(ctx context.Context, err error) error {
	if ctx == nil || err == nil {
		return err
	}
	at, readCause := time.Now(), context.Cause(ctx)
	if !onlyReadContextCauses(err) {
		return err
	}
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	if f == nil {
		return err
	}
	var winner error
	if w := answerwindow.FromContext(f.phase); w != nil {
		winner = w.OverallDeadlineCause()
	}
	return &publicationReadObservation{
		frame: f, cause: err, at: at, winner: winner, readCause: readCause,
	}
}

// PublicationReadFact returns an actual observation leaf without removing its
// private frame/phase binding. Wrappers must be checked by their owning layer.
func PublicationReadFact(err error) (error, time.Time) {
	if result, ok := err.(*publicationReadObservation); ok && onlyReadContextCauses(result.cause) {
		return result, result.at
	}
	return nil, time.Time{}
}

// PublicationReadTime exposes only the time of a fully observed error tree.
// Bare context errors and mixed unknown branches have no observation.
func PublicationReadTime(err error) (time.Time, bool) {
	if result, ok := err.(*publicationReadObservation); ok {
		return result.at, onlyReadContextCauses(result.cause)
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		if len(causes) == 0 {
			return time.Time{}, false
		}
		var first time.Time
		for _, cause := range causes {
			at, ok := PublicationReadTime(cause)
			if !ok {
				return time.Time{}, false
			}
			if first.IsZero() || at.Before(first) {
				first = at
			}
		}
		return first, true
	case interface{ Unwrap() error }:
		return PublicationReadTime(e.Unwrap())
	default:
		return time.Time{}, false
	}
}

func samePublicationRead(err error, frame *publicationFrame, winner error) bool {
	if result, ok := err.(*publicationReadObservation); ok {
		return result.frame == frame && result.winner == winner && result.readCause == winner
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !samePublicationRead(cause, frame, winner) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return samePublicationRead(e.Unwrap(), frame, winner)
	default:
		return false
	}
}

// HasPublicationFrame enables per-operation read observation only in a live
// server publication context. It never enables an authorization fallback.
func HasPublicationFrame(ctx context.Context) bool {
	f, _ := ctx.Value(publicationKey{}).(*publicationFrame)
	return f != nil
}
