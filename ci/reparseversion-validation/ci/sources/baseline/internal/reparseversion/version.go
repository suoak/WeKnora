// Package reparseversion implements an opt-in, local reference model for
// ordinary file/manual version publication. It has no database, queue, model,
// authorization-provider or index-client integration. See the persistence
// contract before adapting this model to production.
package reparseversion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"sync"
)

var (
	ErrDisabled = errors.New("version publication disabled")
	ErrScope    = errors.New("ordinary file/manual scope required")
	ErrRevoked  = errors.New("access revoked or authorization epoch changed")
	ErrStale    = errors.New("candidate or task superseded")
	ErrManifest = errors.New("invalid output manifest or index receipt")
	ErrNotReady = errors.New("candidate not ready for publication")
	ErrUnknown  = errors.New("commit outcome unknown; reconcile before continuing")
)

// Scope must be supplied by a trusted adapter after existing protocol checks.
// PersonalManaged represents the server's protocol classification, not a flag
// accepted from a request. A candidate never grants authority to read its body.
type Scope struct {
	Tenant              uint64
	KB, Knowledge, Kind string
	PersonalManaged     bool
}

type Options struct{ Enabled bool } // The zero value is disabled.

type Output struct {
	ID, Parent, Kind, Content string // Kind is text or question; each has its own ID.
}

type Token struct {
	Scope                   Scope
	Version, Base, Task     string
	Generation, AccessEpoch uint64
}

// Receipt attests an exact immutable manifest and logical source IDs. External
// stores must also bind physical namespace/backend identity in a real adapter.
type Receipt struct {
	Scope           Scope
	Version, Digest string
	IDs             []string
}

type Outcome uint8

const (
	Unknown Outcome = iota
	Committed
	Rejected
)

type candidate struct {
	token             Token
	outputs           []Output
	digest            string
	sql, external     bool
	failed, published bool
}

// Model serializes its local authority, candidate and pointer operations with
// one mutex. This is a reference for the required SQL transaction boundary,
// not a substitute for cross-process locking or production authorization.
type Model struct {
	mu                         sync.Mutex
	scope                      Scope
	enabled, canRead, canWrite bool
	active                     string
	generation, epoch          uint64
	versions                   map[string][]Output
	attempts                   map[string]*candidate
	current, unresolved        string
}

func New(scope Scope, active string, outputs []Output, opts Options) (*Model, error) {
	if scope.Tenant == 0 || scope.KB == "" || scope.Knowledge == "" ||
		(scope.Kind != "file" && scope.Kind != "manual") || scope.PersonalManaged {
		return nil, ErrScope
	}
	if active == "" {
		return nil, ErrManifest
	}
	if _, err := manifest(outputs); err != nil {
		return nil, err
	}
	return &Model{scope: scope, enabled: opts.Enabled, canRead: true, canWrite: true,
		active: active, epoch: 1, versions: map[string][]Output{active: clone(outputs)},
		attempts: make(map[string]*candidate)}, nil
}

// SetAccess models an authoritative permission/lifecycle change. Every change
// advances an epoch, so revoke/regrant cannot revive an old task.
func (m *Model) SetAccess(read, write bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.epoch++
	m.canRead, m.canWrite = read, write
}

// Begin creates a fresh candidate without resetting the active version. A new
// task supersedes prior deliveries, but an unresolved commit blocks admission.
func (m *Model) Begin(version, task string) (Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled {
		return Token{}, ErrDisabled
	}
	if !m.canWrite {
		return Token{}, ErrRevoked
	}
	if m.unresolved != "" {
		return Token{}, ErrUnknown
	}
	if version == "" || task == "" || m.versions[version] != nil || m.attempts[version] != nil {
		return Token{}, ErrStale
	}
	for _, prior := range m.attempts {
		if prior.token.Task == task {
			return Token{}, ErrStale
		}
	}
	m.generation++
	t := Token{Scope: m.scope, Version: version, Base: m.active, Task: task, Generation: m.generation, AccessEpoch: m.epoch}
	m.attempts[version] = &candidate{token: t}
	m.current = version
	return t, nil
}

func (m *Model) currentCandidate(t Token) (*candidate, error) {
	if !m.enabled {
		return nil, ErrDisabled
	}
	if !m.canWrite || t.AccessEpoch != m.epoch {
		return nil, ErrRevoked
	}
	c := m.attempts[t.Version]
	if c == nil || c.token != t || m.current != t.Version || c.failed ||
		c.published || t.Base != m.active {
		return nil, ErrStale
	}
	if m.unresolved != "" {
		return nil, ErrUnknown
	}
	return c, nil
}

// Stage seals the candidate once. Neither an input slice nor a returned body
// aliases internal state. IDs cannot overlap any retained version or candidate.
func (m *Model) Stage(t Token, outputs []Output) (Receipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.currentCandidate(t)
	if err != nil {
		return Receipt{}, err
	}
	if c.outputs != nil {
		return Receipt{}, ErrStale
	}
	digest, err := manifest(outputs)
	if err != nil {
		return Receipt{}, err
	}
	used := map[string]bool{}
	for _, rows := range m.versions {
		for _, row := range rows {
			used[row.ID] = true
		}
	}
	for _, other := range m.attempts {
		for _, row := range other.outputs {
			used[row.ID] = true
		}
	}
	for _, row := range outputs {
		if used[row.ID] {
			return Receipt{}, ErrManifest
		}
	}
	c.outputs, c.digest = clone(outputs), digest
	return receipt(t, digest, outputs), nil
}

// ConfirmIndex records one exact SQL or external-index receipt. A count-only
// receipt, reused parent ID for questions, or a stale digest cannot pass.
func (m *Model) ConfirmIndex(t Token, r Receipt, external bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.currentCandidate(t)
	if err != nil {
		return err
	}
	if c.outputs == nil || r.Scope != m.scope || r.Version != t.Version || r.Digest != c.digest || !sameIDs(r.IDs, c.outputs) {
		return ErrManifest
	}
	if external {
		c.external = true
	} else {
		c.sql = true
	}
	return nil
}

// Fail marks only the candidate terminal, retaining all active data. Stale
// failure deliveries cannot affect a newer attempt or a published version.
func (m *Model) Fail(t Token) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.currentCandidate(t)
	if err != nil {
		return err
	}
	c.failed = true
	return nil
}

// Publish injects the result of a modeled pointer/receipt transaction. The
// caller must not interpret a transport error as Rejected. Unknown quarantines
// the attempt and preserves both versions until authoritative reconciliation.
func (m *Model) Publish(t Token, result Outcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.currentCandidate(t)
	if err != nil {
		return err
	}
	if c.outputs == nil || !c.sql || !c.external {
		return ErrNotReady
	}
	switch result {
	case Committed:
		m.commit(c)
		return nil
	case Rejected:
		c.failed = true
		return nil
	case Unknown:
		m.unresolved = t.Version
		return ErrUnknown
	default:
		return ErrManifest
	}
}

// Reconcile accepts only a known outcome for the exact quarantined token. A
// committed outcome after an authority change remains quarantined for operator
// reconciliation; this model does not guess a safe cross-resource rollback.
func (m *Model) Reconcile(t Token, result Outcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.attempts[t.Version]
	if c == nil || c.token != t || m.unresolved != t.Version || m.active != t.Base {
		return ErrStale
	}
	switch result {
	case Rejected:
		c.failed = true
	case Committed:
		if !m.canWrite || m.epoch != t.AccessEpoch {
			return ErrRevoked
		}
		m.commit(c)
	default:
		return ErrUnknown
	}
	m.unresolved = ""
	return nil
}

func (m *Model) commit(c *candidate) {
	m.versions[c.token.Version] = clone(c.outputs)
	m.active = c.token.Version
	c.published = true
}

// Read returns only the active snapshot under current read authority. Candidate
// failure does not disable the old version; permission revocation does.
func (m *Model) Read() (string, []Output, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.canRead {
		return "", nil, ErrRevoked
	}
	return m.active, clone(m.versions[m.active]), nil
}

// Retained reports metadata only; the model deliberately has no delete API.
func (m *Model) Retained() (versions, candidates int, unresolved bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.versions), len(m.attempts), m.unresolved != ""
}

func clone(rows []Output) []Output { return append([]Output(nil), rows...) }

func manifest(rows []Output) (string, error) {
	if len(rows) == 0 {
		return "", ErrManifest
	}
	ids := make(map[string]Output, len(rows))
	for _, row := range rows {
		if row.ID == "" || row.Content == "" || (row.Kind != "text" && row.Kind != "question") {
			return "", ErrManifest
		}
		if _, exists := ids[row.ID]; exists {
			return "", ErrManifest
		}
		ids[row.ID] = row
	}
	for _, row := range rows {
		if row.Kind == "text" && row.Parent != "" {
			return "", ErrManifest
		}
		if row.Kind == "question" {
			parent, ok := ids[row.Parent]
			if !ok || parent.Kind != "text" {
				return "", ErrManifest
			}
		}
	}
	ordered := clone(rows)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	b, err := json.Marshal(ordered)
	if err != nil {
		return "", ErrManifest
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func receipt(t Token, digest string, rows []Output) Receipt {
	r := Receipt{Scope: t.Scope, Version: t.Version, Digest: digest, IDs: make([]string, len(rows))}
	for i, row := range rows {
		r.IDs[i] = row.ID
	}
	return r
}

func sameIDs(ids []string, rows []Output) bool {
	if len(ids) != len(rows) {
		return false
	}
	want := make(map[string]bool, len(rows))
	for _, row := range rows {
		want[row.ID] = true
	}
	for _, id := range ids {
		if !want[id] {
			return false
		}
		delete(want, id)
	}
	return len(want) == 0
}
