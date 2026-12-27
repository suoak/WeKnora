// Package reparseversion implements an opt-in, local reference model for
// ordinary file/manual version publication. It has no database, queue, model,
// authorization-provider or index-client integration. See the persistence
// contract before adapting this model to production.
package reparseversion

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"unicode/utf8"
)

var (
	ErrDisabled   = errors.New("version publication disabled")
	ErrScope      = errors.New("ordinary file/manual scope required")
	ErrRevoked    = errors.New("access revoked or authorization epoch changed")
	ErrStale      = errors.New("candidate or task superseded")
	ErrManifest   = errors.New("invalid output manifest or index receipt")
	ErrNotReady   = errors.New("candidate not ready for publication")
	ErrUnknown    = errors.New("commit outcome unknown; reconcile before continuing")
	ErrCapability = errors.New("index cannot isolate versions or verify readiness")
	ErrReconciler = errors.New("system reconciler authority and commit receipt required")
)

// Scope must be supplied by a trusted adapter after existing protocol checks.
// PersonalManaged represents the server's protocol classification, not a flag
// accepted from a request. A candidate never grants authority to read its body.
type Scope struct {
	Tenant              uint64
	KB, Knowledge, Kind string
	PersonalManaged     bool
}

// IndexTarget binds an exact physical store; namespaces are version suffixed.
type IndexTarget struct {
	Backend, Namespace, Model string
	Dimension                 int
}

type IndexCapabilities struct {
	VersionFilter, IsolatedNamespace, VerifiedReadiness bool
}

// Options is trusted adapter configuration. The zero value disables writes.
type Options struct {
	Enabled       bool
	SQL, External IndexTarget
	Capabilities  IndexCapabilities
	ReconcilerID  string
}

type Output struct {
	ID, Parent, Kind, Content string // Kind is text or question; each has its own ID.
}

type Token struct {
	Scope                   Scope
	Version, Base, Task     string
	Generation, AccessEpoch uint64
}

// Receipt binds the exact immutable manifest, task and physical index target.
// Stage returns a template without readiness; only trusted adapters attest it.
type Receipt struct {
	Scope           Scope
	Version, Digest string
	IDs             []string
	Token           Token
	Target          IndexTarget
	Revision        uint64
	Readiness       Readiness
}

// Readiness is the reference model's trusted adapter attestation, not a remote
// probe or signature. Every field must match the immutable candidate receipt.
type Readiness struct {
	Token     Token
	Target    IndexTarget
	Digest    string
	Revision  uint64
	Queryable bool
}

// ReconcileAuthority must come from a trusted system-principal adapter, never
// from request JSON. Receipt is the canonical SQL commit-decision receipt ID.
type ReconcileAuthority struct {
	Principal, Receipt string
	System             bool
}

type DecisionRecord struct {
	Token                       Token
	Outcome                     Outcome
	Authority                   ReconcileAuthority
	ObservedAccessEpoch         uint64
	AuthorityChanged            bool
	ObservedRead, ObservedWrite bool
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
	options                    Options
	enabled, canRead, canWrite bool
	active                     string
	generation, epoch          uint64
	versions                   map[string][]Output
	attempts                   map[string]*candidate
	current, unresolved        string
	decisions                  []DecisionRecord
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
	if opts.Enabled && (!validTarget(opts.SQL) || !validTarget(opts.External) ||
		!opts.Capabilities.VersionFilter || !opts.Capabilities.IsolatedNamespace ||
		!opts.Capabilities.VerifiedReadiness || opts.ReconcilerID == "") {
		return nil, ErrCapability
	}
	return &Model{scope: scope, options: opts, enabled: opts.Enabled, canRead: true, canWrite: true,
		active: active, epoch: 1, versions: map[string][]Output{active: clone(outputs)},
		attempts: make(map[string]*candidate)}, nil
}

// SetAccess models an authoritative permission/lifecycle change. Every change
// advances an epoch even for unchanged booleans, so replayed authority events
// fail closed. This ordinary-document model requires read AND write for writes.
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
	if !m.canRead || !m.canWrite {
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
	if !m.canRead || !m.canWrite || t.AccessEpoch != m.epoch {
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
	return receipt(t, digest, outputs, m.target(t.Version, false)), nil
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
	target := m.target(t.Version, external)
	proof := Readiness{Token: t, Target: target, Digest: c.digest, Revision: t.Generation, Queryable: true}
	if c.outputs == nil || r.Scope != m.scope || r.Version != t.Version || r.Token != t ||
		r.Target != target || r.Revision != t.Generation || r.Readiness != proof ||
		r.Digest != c.digest || !sameIDs(r.IDs, c.outputs) {
		return ErrManifest
	}
	if external {
		if !c.sql {
			return ErrNotReady
		}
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

// Reconcile records an authoritative past decision, never a new publication
// authorization. A late commit converges the pointer even after revocation,
// but cannot change current permissions or revive any old worker token.
func (m *Model) Reconcile(t Token, result Outcome, authority ReconcileAuthority) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !authority.System || authority.Principal != m.options.ReconcilerID ||
		authority.Principal == "" || authority.Receipt == "" {
		return ErrReconciler
	}
	for _, prior := range m.decisions {
		if prior.Token == t {
			if prior.Outcome == result && prior.Authority == authority {
				return nil
			}
			return ErrStale
		}
		if prior.Authority.Receipt == authority.Receipt {
			return ErrStale
		}
	}
	c := m.attempts[t.Version]
	if c == nil || c.token != t || m.unresolved != t.Version || m.active != t.Base {
		return ErrStale
	}
	switch result {
	case Rejected:
		c.failed = true
	case Committed:
		m.commit(c)
	default:
		return ErrUnknown
	}
	m.decisions = append(m.decisions, DecisionRecord{Token: t, Outcome: result, Authority: authority,
		ObservedAccessEpoch: m.epoch, AuthorityChanged: m.epoch != t.AccessEpoch,
		ObservedRead: m.canRead, ObservedWrite: m.canWrite})
	m.unresolved = ""
	return nil
}

// Decisions returns copied metadata for privileged audit adapters; no content.
func (m *Model) Decisions() []DecisionRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]DecisionRecord(nil), m.decisions...)
}

// ReadExternal models an exact index query with no alias/old-version fallback.
// A backend failure must be returned by the real adapter, never retried against
// another version, namespace, model or dimension.
func (m *Model) ReadExternal(version string, target IndexTarget) ([]Output, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.canRead {
		return nil, ErrRevoked
	}
	if !validTarget(m.options.External) || !m.options.Capabilities.VersionFilter ||
		!m.options.Capabilities.IsolatedNamespace || !m.options.Capabilities.VerifiedReadiness {
		return nil, ErrCapability
	}
	if version != m.active {
		return nil, ErrStale
	}
	if target != m.target(version, true) {
		return nil, ErrManifest
	}
	return clone(m.versions[version]), nil
}

func validTarget(t IndexTarget) bool {
	return t.Backend != "" && t.Namespace != "" && t.Model != "" && t.Dimension > 0
}

func (m *Model) target(version string, external bool) IndexTarget {
	t := m.options.SQL
	if external {
		t = m.options.External
	}
	t.Namespace += "/" + version
	return t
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
		if !utf8.ValidString(row.ID) || !utf8.ValidString(row.Parent) || !utf8.ValidString(row.Content) {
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
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	// A bytes.Buffer writer and this fixed string-only schema cannot fail.
	_ = encoder.Encode(ordered)
	h := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte{'\n'}))
	return hex.EncodeToString(h[:]), nil
}

func receipt(t Token, digest string, rows []Output, target IndexTarget) Receipt {
	r := Receipt{Scope: t.Scope, Version: t.Version, Token: t, Target: target, Revision: t.Generation,
		Digest: digest, IDs: make([]string, len(rows))}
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
