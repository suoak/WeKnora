package access

import (
	"context"
	"database/sql"
	"errors"
	"sync"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// The ledger is shared by all three lifetimes. It is private to this operation;
// callers cannot install one through a context or reset a consumed reservation.
type nativeD1NamespaceParent struct {
	queryLimit                                               uint64
	originalUse                                              *webScopeUse
	affected                                                 map[types.NativeWikiNamespaceD1Identity]struct{}
	actualDriverQueries, registeredRows                      uint64
	headerKinds, zeroFenceKinds, materialKinds, profileKinds [25]uint64
	base, fork                                               context.Context
	cancel                                                   context.CancelFunc
	inventory                                                *types.NativeWikiKBGuardInventory
	candidates                                               map[string]string
	lifetimes                                                uint8
	encoded                                                  uint64
	ctx                                                      context.Context
	txAttempts                                               uint64
	op                                                       *nativeDefaultNamespaceOperation
	readers                                                  nativeD1NamespaceReaders
	frameReaders                                             nativeD1NamespaceReaders
	owner                                                    *nativeWikiNamespaceA0Owner
	phase                                                    types.NativeWikiNamespaceD1Phase
	raw, rows, queries, ordinal                              uint64
	// ownMu guards the owner pointer and the immutable published snapshot so
	// a snapshot accessor never reads mutable ledger fields concurrently with
	// another lease. It never serializes driver calls.
	ownMu     sync.Mutex
	published *NativeEnabledLedgerSnapshot
}

// publishSnapshot stores an immutable end-of-lease scalar snapshot. Called by
// the sole owner goroutine after the lease has fully settled; concurrent
// readers see only complete snapshots.
func (d *nativeD1NamespaceParent) publishSnapshot(snap NativeEnabledLedgerSnapshot) {
	if d == nil {
		return
	}
	d.ownMu.Lock()
	d.published = &snap
	d.ownMu.Unlock()
}

// readSnapshot returns the last immutable published snapshot, or the zero
// value when no lease has settled yet. It never reads mutable ledger fields.
func (d *nativeD1NamespaceParent) readSnapshot() NativeEnabledLedgerSnapshot {
	if d == nil {
		return NativeEnabledLedgerSnapshot{}
	}
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	if d.published == nil {
		return NativeEnabledLedgerSnapshot{}
	}
	return *d.published
}

// claimOwner installs owner only if the ledger's current owner is the exact
// expected prior owner (nil for the first lease). Each lease claim is
// serialized under ownMu so two concurrent leases cannot both observe the
// same prior owner and overwrite one another. The caller must have observed
// the prior lease's done channel closed before claiming.
func (d *nativeD1NamespaceParent) claimOwner(prior, owner *nativeWikiNamespaceA0Owner) error {
	if d == nil || owner == nil || owner.state == nil || owner.state.d1 != d {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	if d.owner != prior {
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	d.owner = owner
	return nil
}

// claimFrameOwner claims the enabled operation frame lifetime: it checks the
// prior owner and the frozen 3-lifetime ceiling, increments lifetimes and
// installs owner atomically under ownMu.
func (d *nativeD1NamespaceParent) claimFrameOwner(prior, owner *nativeWikiNamespaceA0Owner) error {
	if d == nil || owner == nil || owner.state == nil || owner.state.d1 != d {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	if d.owner != prior {
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	if d.lifetimes >= 3 {
		return &types.WikiMetadataReadBudgetError{}
	}
	d.lifetimes++
	d.owner = owner
	return nil
}

// advanceOrdinaryFrame transitions an ordinary (non-enabled) D1 parent from
// prefix to frame, checking the exact prior lifetime count under ownMu.
func (d *nativeD1NamespaceParent) advanceOrdinaryFrame() error {
	if d == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	if d.phase != types.NativeWikiNamespaceD1PhasePrefix || d.lifetimes != 1 {
		return types.ErrNativeWikiNamespaceD1
	}
	d.phase = types.NativeWikiNamespaceD1PhaseFrame
	d.lifetimes++
	return nil
}

// beginOrdinaryLifetime enters the prefix (expect=0) or fresh (expect=2)
// lifetime of an ordinary D1 parent under ownMu with the frozen 3 ceiling.
func (d *nativeD1NamespaceParent) beginOrdinaryLifetime(expect uint8, next types.NativeWikiNamespaceD1Phase) error {
	if d == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	if d.lifetimes != expect || d.lifetimes >= 3 {
		return types.ErrNativeWikiNamespaceD1
	}
	d.phase = next
	d.lifetimes++
	return nil
}

func (d *nativeD1NamespaceParent) currentOwner() *nativeWikiNamespaceA0Owner {
	if d == nil {
		return nil
	}
	d.ownMu.Lock()
	defer d.ownMu.Unlock()
	return d.owner
}

func (d *nativeD1NamespaceParent) queryCeiling() uint64 {
	if d.queryLimit != 0 {
		return d.queryLimit
	}
	return 131072
}

type nativeD1TerminalState struct {
	enabled                                       *nativeEnabledD1IssuedTerminal
	aliasBytes                                    uint64
	clockKinds                                    uint8
	kind                                          types.NativeWikiNamespaceD1Kind
	read                                          *nativeDefaultNamespaceRead
	headerRows                                    *sql.Rows
	attempted, headerOpen, fenced, material, done bool
	scanned                                       bool
	scanUsed                                      bool
	header                                        types.NativeWikiNamespaceD1Header
	predicate                                     types.NativeWikiNamespaceD1Predicate
}

func (p *nativeA0Pool) d1AdmitQueryLocked(c *NativeWikiNamespaceA0Call) error {
	parent := p.provenance.n.d1
	if parent == nil {
		return p.nAdmitQueryLocked(c)
	}
	if parent.queries >= parent.queryCeiling() {
		return &types.WikiMetadataReadBudgetError{}
	}
	parent.queries++
	if parent.registeredRows >= 131072 {
		return &types.WikiMetadataReadBudgetError{}
	}
	if err := parent.reserveEncoded(256); err != nil {
		return err
	}
	if c.n.enabledIdentity != nil || c.n.enabledStep != nil {
		return p.nAdmitQueryLocked(c)
	}
	if c.n.released >= types.NativeWikiNamespaceD1ReleasedAlive && c.n.released <= types.NativeWikiNamespaceD1ReleasedDenied && c.n.read != nil && !c.n.read.attempted {
		if err := parent.reserve(1024+64+8, 1); err != nil {
			return err
		}
		kind := types.NativeWikiNamespaceD1LegacyAlive
		if c.n.released == types.NativeWikiNamespaceD1ReleasedInvalid {
			kind = types.NativeWikiNamespaceD1LegacyInvalidSourceUnion
		}
		if c.n.released == types.NativeWikiNamespaceD1ReleasedDenied {
			kind = types.NativeWikiNamespaceD1LegacyDeniedBatch
		}
		parent.materialKinds[kind]++
		return p.nAdmitQueryLocked(c)
	}
	if c.n.read != nil && !c.n.read.attempted {
		columns := uint64(1)
		scalar := false
		switch c.n.read.kind {
		case types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNRevocationSQL, types.NativeWikiNamespaceNLocalSQL, types.NativeWikiNamespaceNDeniedSQL:
			scalar = true
		case types.NativeWikiNamespaceNClassificationSQL:
			scalar = true
			columns = 3
		}
		if scalar {
			if err := parent.reserve(1024+(64+8)*columns, 1); err != nil {
				return err
			}
			kind := types.NativeWikiNamespaceD1Evaluation
			switch c.n.read.kind {
			case types.NativeWikiNamespaceNRevocationSQL:
				kind = types.NativeWikiNamespaceD1ExplicitRevocation
			case types.NativeWikiNamespaceNLocalSQL:
				kind = types.NativeWikiNamespaceD1LocalAlive
			case types.NativeWikiNamespaceNDeniedSQL:
				kind = types.NativeWikiNamespaceD1DocumentDenied
				if c.n.id == "" {
					kind = types.NativeWikiNamespaceD1WholeKBDenied
				}
			case types.NativeWikiNamespaceNClassificationSQL:
				kind = types.NativeWikiNamespaceD1SourceClass
			}
			parent.materialKinds[kind]++
			return p.nAdmitQueryLocked(c)
		}
	}
	if len(c.n.d1) == 0 {
		return types.ErrNativeWikiNamespaceD1
	}
	t := c.n.d1[len(c.n.d1)-1]
	if t.headerOpen {
		if t.attempted || t.headerRows != nil {
			return types.ErrNativeWikiNamespaceD1
		}
		t.attempted = true
		parent.headerKinds[t.kind]++
		if t.fenced {
			parent.zeroFenceKinds[t.kind]++
		}
		return nil
	}
	if !t.material || t.done {
		return types.ErrNativeWikiNamespaceD1
	}
	if t.read != c.n.read {
		return types.ErrNativeWikiNamespaceD1
	}
	parent.materialKinds[t.kind]++
	return p.nAdmitQueryLocked(c)
}

func (p *nativeA0Pool) d1Call(db *gorm.DB) (*NativeWikiNamespaceA0Call, *nativeD1NamespaceParent, error) {
	c, err := p.nCall(db)
	if err != nil {
		return nil, nil, err
	}
	parent := p.provenance.n.d1
	if parent == nil || parent.phase < types.NativeWikiNamespaceD1PhasePrefix || parent.phase > types.NativeWikiNamespaceD1PhaseFresh {
		return nil, nil, p.nPoison(types.ErrNativeWikiNamespaceD1)
	}
	return c, parent, nil
}

func d1Frontier(kind types.NativeWikiNamespaceD1Kind) (uint64, uint64) {
	switch kind {
	case types.NativeWikiNamespaceD1User:
		return 1, 13
	case types.NativeWikiNamespaceD1MemberGet:
		return 1, 10
	case types.NativeWikiNamespaceD1MemberList:
		return 4096, 10
	case types.NativeWikiNamespaceD1Tenants:
		return 4096, 22
	case types.NativeWikiNamespaceD1PrivateOwner:
		return 1, 1
	case types.NativeWikiNamespaceD1KnowledgeBase:
		return 1, 28
	case types.NativeWikiNamespaceD1Document:
		return 1, 30
	case types.NativeWikiNamespaceD1AssetVersion:
		return 1, 3
	case types.NativeWikiNamespaceD1ManagedTenant:
		return 1, 1
	case types.NativeWikiNamespaceD1SourceHandoff:
		return 1, 6
	case types.NativeWikiNamespaceD1ObservedAssetVersions:
		return 4096, 4
	case types.NativeWikiNamespaceD1KnowledgeBaseClock, types.NativeWikiNamespaceD1KnowledgeBaseAddition:
		return 1, 1
	default:
		return 0, 0 // Incomplete recipes explicitly refuse until integrated.
	}
}

// Must be called with state.mu held. Charges are monotonic, including failures.
func (d *nativeD1NamespaceParent) reserve(raw, rows uint64) error {
	if raw > 16<<20 || d.raw > (16<<20)-raw || rows > 131072 || d.rows > 131072-rows {
		return &types.WikiMetadataReadBudgetError{}
	}
	d.raw += raw
	d.rows += rows
	return nil
}

// Called under the current state's lock, or before any lifetime exists.
// Reservations are monotonic. These bound known copies, not all Go/SQLite heap.
func (d *nativeD1NamespaceParent) reserveEncoded(bytes uint64) error {
	if bytes > 32<<20 || d.encoded > (32<<20)-bytes {
		return &types.WikiMetadataReadBudgetError{}
	}
	d.encoded += bytes
	return nil
}
func (d *nativeD1NamespaceParent) addAffected(kind uint8, id string, tenant uint64) error {
	if id == "" && tenant == 0 {
		return nil
	}
	key := types.NativeWikiNamespaceD1Identity{Kind: kind, ID: id, Tenant: tenant}
	if _, exists := d.affected[key]; exists {
		return nil
	}
	if len(d.affected) >= 4096 || len(id) > 256 {
		return &types.WikiMetadataReadBudgetError{}
	}
	if err := d.reserveEncoded(64 + uint64(len(id))); err != nil {
		return err
	}
	d.affected[key] = struct{}{}
	return nil
}

func (d *nativeD1NamespaceParent) chargeDocumentStamp(k *types.Knowledge) error {
	owner := d.currentOwner()
	if owner == nil || owner.state == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	s := owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := d.addAffected(2, k.ID, 0); err != nil {
		s.poison = s.poisonJoin(34, err)
		return err
	}
	if err := d.addAffected(1, k.KnowledgeBaseID, 0); err != nil {
		s.poison = s.poisonJoin(34, err)
		return err
	}
	// Channel/FileHash byte conversions, streaming metadata input, hash output
	// and the fixed stamp/record copies are reserved before hashing/allocation.
	err := d.reserveEncoded(4*uint64(len(k.Channel)+len(k.FileHash)+len(k.Metadata)) + 512)
	s.poison = s.poisonJoin(34, err)
	return err
}

func (op *nativeDefaultNamespaceOperation) chargeD1ScopeCopies() error {
	if op.d1 == nil {
		return nil
	}
	var bytes, count uint64
	count += uint64(len(op.workspaces.tenantIDs) + len(op.workspaces.grants) + len(op.workspaces.grantList))
	for _, id := range op.workspaces.kbFilter {
		bytes += uint64(len(id))
		count++
	}
	for id := range op.workspaces.kbFilterSet {
		bytes += uint64(len(id))
		count++
	}
	for id := range op.originKBs {
		bytes += uint64(len(id))
		count++
	}
	for id, sel := range op.originSelections {
		bytes += uint64(len(id))
		count++
		for _, v := range sel.IDs {
			bytes += uint64(len(v))
			count++
		}
	}
	op.scope.observedMu.Lock()
	for id, b := range op.scope.observed {
		bytes += uint64(len(id) + len(b.kb))
		count++
	}
	op.scope.observedMu.Unlock()
	for id, b := range op.expectedDocs {
		bytes += uint64(len(id) + len(b.kb))
		count++
	}
	for id, stamp := range op.expectedMaterials {
		bytes += uint64(len(id) + len(stamp))
		count++
	}
	s := op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	err := op.d1.reserveEncoded(4*bytes + 256*count + 1024)
	s.poison = s.poisonJoin(35, err)
	return err
}

func (op *nativeDefaultNamespaceOperation) chargeD1WorkspaceIdentity(a *WebWorkspaceAccess) error {
	if op.d1 == nil || a == nil {
		return nil
	}
	bytes := uint64(1024 + 64*(len(a.tenantIDs)+len(a.grants)+len(a.grantList)))
	for _, id := range a.kbFilter {
		bytes += uint64(len(id)) + 64
	}
	for id := range a.kbFilterSet {
		bytes += uint64(len(id)) + 64
	}
	if a.scope != nil {
		bytes += uint64(64 * len(a.scope.TenantIDs))
		for _, id := range a.scope.KnowledgeBaseIDs {
			bytes += uint64(len(id)) + 64
		}
	}
	if op.owner == nil {
		return op.d1.reserveEncoded(bytes)
	}
	s := op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	err := op.d1.reserveEncoded(bytes)
	s.poison = s.poisonJoin(36, err)
	return err
}

func (op *nativeDefaultNamespaceOperation) chargeD1LegacyCopies() error {
	if op.d1 == nil {
		return nil
	}
	count, bytes, err := op.legacy.D1CopyFootprint()
	if err != nil {
		return err
	}
	s := op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	err = op.d1.reserveEncoded(4*bytes + 1024*count + 1024)
	s.poison = s.poisonJoin(37, err)
	return err
}

func (p *nativeA0Pool) NativeWikiNamespaceD1HeaderBegin(db *gorm.DB, kind types.NativeWikiNamespaceD1Kind) error {
	c, parent, err := p.d1Call(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(e error) error { s.poison = s.poisonJoin(38, e); return e }
	frontier, _ := d1Frontier(kind)
	roleOK := kind == types.NativeWikiNamespaceD1User && c.role == NativeWikiNamespaceA0Users || (kind == types.NativeWikiNamespaceD1MemberGet || kind == types.NativeWikiNamespaceD1MemberList) && c.role == NativeWikiNamespaceA0Members || kind == types.NativeWikiNamespaceD1Tenants && c.role == NativeWikiNamespaceA0Tenants
	if kind == types.NativeWikiNamespaceD1PrivateOwner && c.n.read != nil && c.n.read.kind == types.NativeWikiNamespaceNOwnerSQL {
		roleOK = true
	}
	if (kind == types.NativeWikiNamespaceD1KnowledgeBase || kind == types.NativeWikiNamespaceD1KnowledgeBaseClock || kind == types.NativeWikiNamespaceD1KnowledgeBaseAddition) && c.role == NativeWikiNamespaceKBs && c.n.read != nil && c.n.read.kind == 0 {
		roleOK = true
	}
	if kind == types.NativeWikiNamespaceD1Document && c.role == NativeWikiNamespaceDocuments && c.n.read != nil && c.n.read.kind == 0 {
		roleOK = true
	}
	if kind == types.NativeWikiNamespaceD1AssetVersion && (c.role == NativeWikiNamespaceDocuments || c.n.released == types.NativeWikiNamespaceD1ReleasedSource) && c.n.read != nil && c.n.read.kind == types.NativeWikiNamespaceNAssetSQL {
		roleOK = true
	}
	if kind == types.NativeWikiNamespaceD1ManagedTenant && c.n.read != nil && c.n.read.kind == types.NativeWikiNamespaceNTenantSQL {
		roleOK = true
	}
	if kind == types.NativeWikiNamespaceD1SourceHandoff && c.n.read != nil && c.n.read.kind == types.NativeWikiNamespaceNHandoffSQL {
		roleOK = true
	}
	if kind == types.NativeWikiNamespaceD1ObservedAssetVersions && c.n.released == types.NativeWikiNamespaceD1ReleasedAssets && c.n.read != nil && c.n.read.kind == 0 {
		roleOK = true
	}
	if !roleOK {
		return fail(types.ErrNativeWikiNamespaceD1)
	}
	if frontier == 0 || s.current != c || s.phase != nativeA0Active || s.poison != nil || c.ctx.Err() != nil || c.n.read == nil || c.n.read.attempted {
		return fail(errors.Join(types.ErrNativeWikiNamespaceD1, c.ctx.Err()))
	}
	n := c.n
	issued := n.enabledD1Issue
	if p.provenance.n.enabled != nil {
		if issued != nil {
			if issued.db != db || issued.kind != kind || len(n.d1) >= 4 {
				return fail(types.ErrNativeWikiNamespaceD1)
			}
		} else if len(n.d1) == 0 || n.d1[len(n.d1)-1].enabled == nil || n.d1[len(n.d1)-1].enabled.db != db {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
	}
	var terminal *nativeD1TerminalState
	if len(n.d1) > 0 {
		terminal = n.d1[len(n.d1)-1]
	}
	clock := kind == types.NativeWikiNamespaceD1KnowledgeBaseClock || kind == types.NativeWikiNamespaceD1KnowledgeBaseAddition
	if clock && (terminal == nil || terminal.kind != kind) {
		bit := uint8(1)
		if kind == types.NativeWikiNamespaceD1KnowledgeBaseAddition {
			bit = 2
		}
		if terminal == nil || terminal.kind != types.NativeWikiNamespaceD1KnowledgeBase || terminal.material || terminal.headerOpen || terminal.header.Count != 1 || terminal.clockKinds&bit != 0 {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		terminal.clockKinds |= bit
		terminal = &nativeD1TerminalState{kind: kind, read: n.read}
		n.d1 = append(n.d1, terminal)
	} else if terminal != nil && !terminal.material {
		if terminal.kind != kind || terminal.read != n.read || terminal.headerOpen || terminal.header.Count != 0 || terminal.fenced || terminal.predicate.Ordinal == 0 {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		terminal.fenced = true
	} else {
		terminal = &nativeD1TerminalState{kind: kind, read: n.read}
		n.d1 = append(n.d1, terminal)
	}
	if issued != nil {
		if terminal.enabled != nil {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		terminal.enabled = issued
		n.enabledD1Issue = nil
	}
	if parent.ordinal == ^uint64(0) {
		return fail(&types.WikiMetadataReadBudgetError{})
	}
	parent.ordinal++
	if err := parent.reserveEncoded(1024); err != nil {
		return fail(err)
	}
	terminal.predicate = types.NativeWikiNamespaceD1Predicate{Kind: kind, Phase: parent.phase, Ordinal: parent.ordinal, ReservedBytes: terminal.predicate.ReservedBytes}
	terminal.headerOpen = true
	terminal.attempted = false
	terminal.headerRows = nil
	if err := parent.reserve(512+1024+64*4, 1); err != nil {
		return fail(err)
	}
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceD1HeaderDone(db *gorm.DB, h types.NativeWikiNamespaceD1Header, cause error) (types.NativeWikiNamespaceD1Predicate, error) {
	var zero types.NativeWikiNamespaceD1Predicate
	c, parent, err := p.d1Call(db)
	if err != nil {
		return zero, errors.Join(cause, err)
	}
	s := p.state
	s.mu.Lock()
	if len(c.n.d1) == 0 {
		s.mu.Unlock()
		return zero, p.nPoison(errors.Join(cause, types.ErrNativeWikiNamespaceD1))
	}
	t := c.n.d1[len(c.n.d1)-1]
	if !t.headerOpen || !t.attempted || t.headerRows == nil || s.driverInFlight != 0 || s.current != c {
		s.mu.Unlock()
		return zero, p.nPoison(errors.Join(cause, types.ErrNativeWikiNamespaceD1))
	}
	rows := t.headerRows
	s.mu.Unlock()
	cause = errors.Join(cause, rows.Close(), rows.Err())
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(e error) (types.NativeWikiNamespaceD1Predicate, error) {
		s.poison = s.poisonJoin(39, e)
		return zero, e
	}
	t.headerOpen = false
	if cause != nil || s.current != c || s.phase != nativeA0Active || s.poison != nil || c.ctx.Err() != nil {
		return fail(errors.Join(cause, s.poison, c.ctx.Err(), types.ErrNativeWikiNamespaceD1))
	}
	if h.Kind != t.kind || h.Phase != 0 || h.Ordinal != 0 || h.BadTypes != 0 {
		return fail(types.ErrNativeWikiNamespaceD1)
	}
	outer := h.Kind == types.NativeWikiNamespaceD1KnowledgeBase || h.Kind == types.NativeWikiNamespaceD1Document
	if outer && h.Count > 0 {
		if h.VersionLength > 128 {
			return fail(&types.WikiMetadataReadBudgetError{})
		}
		if h.VersionClass < types.NativeWikiNamespaceD1VersionNull || h.VersionClass > types.NativeWikiNamespaceD1VersionReal || h.VersionClass == types.NativeWikiNamespaceD1VersionNull && h.VersionLength != 0 {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
	} else if h.VersionLength != 0 || h.VersionClass != 0 || h.Version != [128]byte{} {
		return fail(types.ErrNativeWikiNamespaceD1)
	}
	frontier, columns := d1Frontier(h.Kind)
	if t.fenced {
		if h.Count != 0 || h.TotalBytes != 0 || h.MaxRowBytes != 0 {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
	} else {
		if h.MaxRowBytes > h.TotalBytes || h.Count == 0 && (h.TotalBytes != 0 || h.MaxRowBytes != 0) {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		if h.Count > frontier {
			if frontier == 4096 {
				return fail(&types.WikiMetadataReadBudgetError{})
			}
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		if h.MaxRowBytes > 256<<10 {
			return fail(&types.WikiMetadataReadBudgetError{})
		}
		if h.TotalBytes > 16<<20 {
			return fail(&types.WikiMetadataReadBudgetError{})
		}
		reserved := h.TotalBytes + 1024 + 64*columns*h.Count
		if err := parent.reserveEncoded(4*h.TotalBytes + 1024 + 128*columns*h.Count); err != nil {
			return fail(err)
		}
		if err := parent.reserve(reserved, h.Count); err != nil {
			return fail(err)
		}
		t.header = h
		t.predicate.ReservedBytes = reserved
	}
	t.predicate.Count = t.header.Count
	t.predicate.RowLimit = 256 << 10
	if (h.Kind == types.NativeWikiNamespaceD1KnowledgeBaseClock || h.Kind == types.NativeWikiNamespaceD1KnowledgeBaseAddition) && (t.header.Count > 0 || t.fenced) {
		if len(c.n.d1) < 2 {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		outer := c.n.d1[len(c.n.d1)-2]
		if outer.kind != types.NativeWikiNamespaceD1KnowledgeBase || outer.material || outer.headerOpen {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		slot := 0
		if t.kind == types.NativeWikiNamespaceD1KnowledgeBaseAddition {
			slot = 1
		}
		if c.n.enabledClockRecords[slot].set {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		c.n.enabledClockRecords[slot] = nativeEnabledClockRecordState{
			set: true, record: types.NativeEnabledD1KBClockRecord{Count: t.header.Count, MaxRowBytes: t.header.MaxRowBytes, TotalBytes: t.header.TotalBytes},
			fenced: t.fenced, ordinal: t.predicate.Ordinal, header: t.header,
		}
		if t.header.Count == 0 && !t.fenced {
			return fail(types.ErrNativeWikiNamespaceD1)
		}
		outer.aliasBytes += h.TotalBytes
		c.n.d1 = c.n.d1[:len(c.n.d1)-1]
	}
	return t.predicate, nil
}

func (p *nativeA0Pool) NativeWikiNamespaceD1MaterialBegin(db *gorm.DB, predicate types.NativeWikiNamespaceD1Predicate) error {
	c, _, err := p.d1Call(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func() error {
		s.poison = s.poisonJoin(40, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	if len(c.n.d1) == 0 || s.current != c || s.phase != nativeA0Active || s.poison != nil || c.ctx.Err() != nil {
		return fail()
	}
	t := c.n.d1[len(c.n.d1)-1]
	if t.predicate != predicate || t.headerOpen || t.material || t.done || t.header.Count == 0 && !t.fenced || c.n.read != t.read || t.read.attempted {
		return fail()
	}
	if t.kind == types.NativeWikiNamespaceD1KnowledgeBase && t.header.MaxRowBytes+t.aliasBytes > 256<<10 {
		s.poison = s.poisonJoin(40, &types.WikiMetadataReadBudgetError{})
		return &types.WikiMetadataReadBudgetError{}
	}
	t.material = true
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceD1MaterialDone(db *gorm.DB, kind types.NativeWikiNamespaceD1Kind, cause error) error {
	c, _, err := p.d1Call(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	s := p.state
	s.mu.Lock()
	if len(c.n.d1) == 0 {
		s.mu.Unlock()
		return p.nPoison(errors.Join(cause, types.ErrNativeWikiNamespaceD1))
	}
	t := c.n.d1[len(c.n.d1)-1]
	if t.kind != kind || !t.material || t.done || s.current != c || s.phase != nativeA0Active || s.driverInFlight != 0 || t.read.rows == nil || !t.read.attempted {
		s.mu.Unlock()
		return p.nPoison(errors.Join(cause, types.ErrNativeWikiNamespaceD1))
	}
	rows := t.read.rows
	if (kind == types.NativeWikiNamespaceD1KnowledgeBase || kind == types.NativeWikiNamespaceD1Document) && t.header.Count > 0 && (!t.read.done || !c.n.entered || !c.n.exited || c.n.read != nil || len(c.n.stack) != 0 || len(c.n.records) != 0) {
		s.mu.Unlock()
		return p.nPoison(errors.Join(cause, types.ErrNativeWikiNamespaceD1))
	}
	s.mu.Unlock()
	closed := errors.Join(rows.Close(), rows.Err())
	// Exact First missing is permitted only after the separate real zero fence.
	// A joined/wrapped operational failure cannot enter this normalization.
	if cause == gorm.ErrRecordNotFound && closed == nil && c.ctx.Err() == nil && t.header.Count == 0 && t.fenced && (kind == types.NativeWikiNamespaceD1User || kind == types.NativeWikiNamespaceD1MemberGet || kind == types.NativeWikiNamespaceD1KnowledgeBase || kind == types.NativeWikiNamespaceD1Document) {
		cause = nil
	}
	cause = errors.Join(cause, closed, c.ctx.Err())
	s.mu.Lock()
	if s.current != c || s.phase != nativeA0Active {
		cause = errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	t.done = true
	if kind <= types.NativeWikiNamespaceD1Tenants || (kind == types.NativeWikiNamespaceD1KnowledgeBase || kind == types.NativeWikiNamespaceD1Document) && t.header.Count == 0 && t.fenced && cause == nil {
		t.read.done = true
	}
	c.n.d1 = c.n.d1[:len(c.n.d1)-1]
	s.poison = s.poisonJoin(41, cause)
	s.mu.Unlock()
	return cause
}
