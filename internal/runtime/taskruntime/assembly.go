// Package taskruntime separates task-client wiring from consumer wiring.
// It does not establish a complete API, worker, or singleton scheduler process.
package taskruntime

import (
	"errors"
	"fmt"
)

// Scope controls only the task subsystem, not the entire application graph.
type Scope uint8

const (
	// Combined preserves the existing all-in-one Redis and Lite behavior.
	Combined Scope = iota
	// EnqueueOnly never registers or starts task consumers or inline handlers.
	EnqueueOnly
	// ConsumerWorker includes an enqueue client for follow-up tasks.
	ConsumerWorker
)

// ErrRedisRequired prevents split scopes from silently consuming inline in Lite mode.
var ErrRedisRequired = errors.New("split task scope requires Redis; inline execution is not an enqueue-only client")

// Wiring contains task-only composition operations, separated from activation.
type Wiring struct {
	ProvideRedisClient      func() error
	ProvideConsumerServers  func() error
	ProvideRedisInspectors  func() error
	InstallRedisLimiter     func() error
	ProvideInlineExecutor   func() error
	InstallInlineLimiter    func() error
	StartRedisConsumers     func() error
	RegisterInlineConsumers func() error
}

// Assembly is an immutable choice shared by provider registration and startup.
type Assembly struct {
	scope Scope
	redis bool
}

// New validates a task scope without creating services or executing hooks.
func New(scope Scope, redisAvailable bool) (Assembly, error) {
	if scope != Combined && scope != EnqueueOnly && scope != ConsumerWorker {
		return Assembly{}, errors.New("unknown task runtime scope")
	}
	if scope != Combined && !redisAvailable {
		return Assembly{}, ErrRedisRequired
	}
	return Assembly{scope: scope, redis: redisAvailable}, nil
}

// Register provides only the selected task components, in legacy order.
func (a Assembly) Register(w Wiring) error {
	var steps []func() error
	if a.redis {
		steps = append(steps, w.ProvideRedisClient)
		if a.scope != EnqueueOnly {
			steps = append(steps, w.ProvideConsumerServers)
		}
		steps = append(steps, w.ProvideRedisInspectors, w.InstallRedisLimiter)
	} else {
		steps = append(steps, w.ProvideInlineExecutor, w.InstallInlineLimiter)
	}
	// Refuse incomplete wiring before executing a partially valid registration.
	for _, step := range steps {
		if step == nil {
			return errors.New("task provider wiring incomplete")
		}
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// Start activates consumers only after application handlers are registered.
// EnqueueOnly cannot evaluate either consumer callback, even if supplied.
func (a Assembly) Start(w Wiring) error {
	if a.scope == EnqueueOnly {
		return nil
	}
	start := w.RegisterInlineConsumers
	if a.redis {
		start = w.StartRedisConsumers
	}
	if start == nil {
		return errors.New("task consumer startup wiring incomplete")
	}
	return start()
}

// ApplicationRole describes a proposed complete process, not a task scope.
type ApplicationRole string

const (
	RoleAll       ApplicationRole = "all"
	RoleAPI       ApplicationRole = "api"
	RoleWorker    ApplicationRole = "worker"
	RoleScheduler ApplicationRole = "scheduler"
)

// CheckApplicationRole rejects unsupported graphs before shared startup runs.
// No verified cluster singleton lease/fence currently protects all schedulers.
func CheckApplicationRole(role ApplicationRole) error {
	switch role {
	case "", RoleAll:
		return nil
	case RoleAPI:
		return errors.New("API assembly incomplete: shared constructors, recovery, maintenance and safety remain")
	case RoleWorker:
		return errors.New("worker assembly incomplete: shared HTTP/bootstrap and scheduler/recovery startup remain")
	case RoleScheduler:
		return errors.New("scheduler refused: no verified cluster singleton lease and dispatch fencing")
	default:
		return fmt.Errorf("unsupported application role %q", role)
	}
}
