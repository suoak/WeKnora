package access

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultWebKnowledgeSearchTimeout is the default total time budget for one
	// strict Web multi-knowledge-base search (authorization, model identity
	// resolution, embedding, retrieval and source validation). It replaces the
	// previous hard-coded 30s per-call deadline, which could not cover a
	// cross-workspace fan-out spanning many tenants and knowledge bases.
	DefaultWebKnowledgeSearchTimeout = 90 * time.Second
	// MinWebKnowledgeSearchTimeout bounds the operator override from below so
	// a tiny value cannot disable the retrieval budget. Parent/tool deadlines
	// still take precedence.
	MinWebKnowledgeSearchTimeout = 1 * time.Second
	// MaxWebKnowledgeSearchTimeout bounds the operator override from above so
	// an extreme value cannot stall a turn beyond the bounded wrapper budget.
	MaxWebKnowledgeSearchTimeout = 600 * time.Second

	// WebKnowledgeSearchTimeoutEnv overrides the strict Web search budget in
	// whole seconds. Non-positive or unparsable values use the default.
	WebKnowledgeSearchTimeoutEnv = "WEKNORA_WEB_KNOWLEDGE_SEARCH_TIMEOUT_SEC"
)

const webCoverageTimeoutMessage = "authorized knowledge coverage timed out; retry this question with a narrower scope"

// WebKnowledgeSearchTimeout returns the configured strict Web search budget.
// It never extends a shorter caller/parent deadline: callers apply it through
// context.WithTimeout, which keeps the earlier parent deadline.
func WebKnowledgeSearchTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(WebKnowledgeSearchTimeoutEnv))
	if raw == "" {
		return DefaultWebKnowledgeSearchTimeout
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds <= 0 {
		return DefaultWebKnowledgeSearchTimeout
	}
	budget := time.Duration(seconds) * time.Second
	if budget < MinWebKnowledgeSearchTimeout {
		return MinWebKnowledgeSearchTimeout
	}
	if budget > MaxWebKnowledgeSearchTimeout {
		return MaxWebKnowledgeSearchTimeout
	}
	return budget
}

// webKnowledgeCoverageTimeoutError carries an optional underlying cause while
// matching both coverage sentinels so existing fail-closed coverage checks stay
// valid while timeout-aware callers can distinguish the cause.
type webKnowledgeCoverageTimeoutError struct {
	cause error
}

func (e *webKnowledgeCoverageTimeoutError) Error() string {
	if e != nil && e.cause != nil {
		return webCoverageTimeoutMessage + ": " + e.cause.Error()
	}
	return webCoverageTimeoutMessage
}

func (e *webKnowledgeCoverageTimeoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *webKnowledgeCoverageTimeoutError) Is(target error) bool {
	return target == ErrWebKnowledgeCoverageTimeout || target == ErrWebKnowledgeCoverageIncomplete
}

// ErrWebKnowledgeCoverageTimeout marks a strict Web coverage failure caused by
// the search time budget expiring (or a parent deadline), not by an
// authorization denial. It is fail-closed exactly like
// ErrWebKnowledgeCoverageIncomplete (errors.Is matches both) and carries a
// distinct safe terminal code so timeouts are never reported as access_denied.
var ErrWebKnowledgeCoverageTimeout error = &webKnowledgeCoverageTimeoutError{}

// NewWebKnowledgeCoverageTimeoutError builds a timeout coverage error carrying
// an optional underlying cause. It matches both coverage sentinels and unwraps
// to the cause (for example context.DeadlineExceeded).
func NewWebKnowledgeCoverageTimeoutError(cause error) error {
	return &webKnowledgeCoverageTimeoutError{cause: cause}
}

// IsWebKnowledgeCoverageTimeout reports whether err is a strict Web coverage
// timeout, including typed sentinels or safe error strings carried across the
// tool-result boundary (where typed errors become text). A bare
// context.DeadlineExceeded belongs to the caller's generic deadline, not to
// strict Web coverage, so it is not matched here.
func IsWebKnowledgeCoverageTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrWebKnowledgeCoverageTimeout) {
		return true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "coverage timed out") || strings.Contains(msg, "search time budget") {
		return true
	}
	return strings.Contains(msg, "coverage") && strings.Contains(msg, "deadline exceeded")
}

// IsWebKnowledgeCoverageFailure reports any strict Web coverage failure
// (timeout or authorization/coverage denial).
func IsWebKnowledgeCoverageFailure(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrWebKnowledgeCoverageIncomplete) ||
		errors.Is(err, ErrWebKnowledgeCoverageTimeout) ||
		IsWebKnowledgeCoverageTimeout(err)
}

// IsWebKnowledgeAuthorizationDenial reports a real authorization/ACL denial
// (ErrForbidden / ErrUnauthorized). Such a denial always takes precedence over
// a strict Web coverage timeout, including in errors.Join combinations.
func IsWebKnowledgeAuthorizationDenial(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized)
}

// IsNonTimeoutWebKnowledgeCoverageFailure reports an explicit non-timeout
// incomplete-coverage sentinel. A timeout coverage error matches
// ErrWebKnowledgeCoverageIncomplete too, so the plain sentinel must be present
// as its own error-chain branch (including inside errors.Join combinations).
func IsNonTimeoutWebKnowledgeCoverageFailure(err error) bool {
	return containsPlainCoverageIncomplete(err)
}

func containsPlainCoverageIncomplete(err error) bool {
	if err == nil {
		return false
	}
	if err == ErrWebKnowledgeCoverageIncomplete {
		return true
	}
	switch unwrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, child := range unwrapped.Unwrap() {
			if containsPlainCoverageIncomplete(child) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return containsPlainCoverageIncomplete(unwrapped.Unwrap())
	}
	return false
}

// WebKnowledgeCoverageErrorMessage returns the safe public message for the
// given coverage failure so clients never see raw provider errors.
func WebKnowledgeCoverageErrorMessage(err error) string {
	if err != nil && IsWebKnowledgeCoverageTimeout(err) {
		return webCoverageTimeoutMessage
	}
	return ErrWebKnowledgeCoverageIncomplete.Error()
}
