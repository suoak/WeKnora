package types

import (
	"context"
	"maps"
	"sort"
	"sync"

	"gorm.io/gorm"
)

// Pure preclone D1 inspection. Prior wiki page observations require the later
// page-proof stage and cannot be erased or represented as already checked.
func CheckNativeWikiNamespaceD1PlainObservations(ctx context.Context) (uint64, uint64, error) {
	if ctx == nil {
		return 0, 0, ErrNativeWikiKBNilContext
	}
	s, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok || s == nil {
		return 0, 0, ErrNativeWikiNamespaceD1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.wikiMetadata) != 0 || s.assetConflict || s.excluded {
		return 0, 0, ErrNativeWikiNamespaceD1
	}
	count := uint64(len(s.nativeBindings) + len(s.kb) + len(s.metadata) + len(s.documents) + len(s.handoffs) + len(s.assetVersions))
	if count > 4096 {
		return count, 0, &WikiMetadataReadBudgetError{}
	}
	var bytes uint64
	add := func(values ...string) bool {
		for _, v := range values {
			if len(v) > 256 {
				return false
			}
			bytes += uint64(len(v))
			if bytes > 1<<20 {
				return false
			}
		}
		return true
	}
	for k, v := range s.nativeBindings {
		if !add(k.ID, k.KB, v.ID, v.KB, v.Owner, v.Source, v.Attempt, v.Manifest, v.FileHash) {
			return count, bytes, &WikiMetadataReadBudgetError{}
		}
	}
	for k := range s.kb {
		if !add(k) {
			return count, bytes, &WikiMetadataReadBudgetError{}
		}
	}
	for k := range s.metadata {
		if !add(k) {
			return count, bytes, &WikiMetadataReadBudgetError{}
		}
	}
	for k, v := range s.documents {
		if !add(k, v) {
			return count, bytes, &WikiMetadataReadBudgetError{}
		}
	}
	for k, v := range s.handoffs {
		if !add(k, v) {
			return count, bytes, &WikiMetadataReadBudgetError{}
		}
	}
	for k, v := range s.assetVersions {
		if !add(k, v.KBID) {
			return count, bytes, &WikiMetadataReadBudgetError{}
		}
	}
	return count, bytes, nil
}

// Data-owner accounting only. Neither a snapshot nor a prepared merge confers
// source authority; scratch validation must use the original released root.
type (
	nativeDefaultLegacyConflict   struct{ Before, After NativeWikiNamespaceNBinding }
	nativeDefaultLegacyBindingKey struct {
		Kind   NativeWikiNamespaceNObservation
		ID, KB string
	}
	nativeDefaultLegacyStamp struct {
		version, epoch     uint64
		conflict, excluded bool
	}
	nativeDefaultLegacyData struct {
		bindings            map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding
		kb, metadata        map[string]bool
		documents, handoffs map[string]string
		assets              map[string]assetReadVersion
		wiki                map[string]wikiMetadataObservation
	}
)

type NativeDefaultLegacyObservationBinding struct {
	original, fork *legacyReadScope
	stamp          nativeDefaultLegacyStamp
	originalData   nativeDefaultLegacyData
	active         bool
}

// Budget-only identity data, never an observation, grant or receipt.
type NativeWikiNamespaceD1Identity struct {
	Kind   uint8
	ID     string
	Tenant uint64
}

func CheckNativeWikiNamespaceD1Affected(ctx context.Context, targets map[NativeWikiNamespaceD1Identity]struct{}) error {
	s, _ := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if s == nil || targets == nil {
		return ErrNativeWikiNamespaceD1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	add := func(kind uint8, id string) error {
		if id == "" {
			return nil
		}
		key := NativeWikiNamespaceD1Identity{Kind: kind, ID: id}
		if _, ok := targets[key]; !ok {
			if len(targets) >= 4096 || len(id) > 256 {
				return &WikiMetadataReadBudgetError{}
			}
			targets[key] = struct{}{}
		}
		return nil
	}
	for kb := range s.kb {
		if err := add(1, kb); err != nil {
			return err
		}
	}
	for kb := range s.metadata {
		if err := add(1, kb); err != nil {
			return err
		}
	}
	for id, kb := range s.documents {
		if err := add(2, id); err != nil {
			return err
		}
		if err := add(1, kb); err != nil {
			return err
		}
	}
	for id, kb := range s.handoffs {
		if err := add(2, id); err != nil {
			return err
		}
		if err := add(1, kb); err != nil {
			return err
		}
	}
	for id, v := range s.assetVersions {
		if err := add(2, id); err != nil {
			return err
		}
		if err := add(1, v.KBID); err != nil {
			return err
		}
	}
	for key, v := range s.nativeBindings {
		if err := add(2, v.ID); err != nil {
			return err
		}
		if err := add(1, v.KB); err != nil {
			return err
		}
		if key.Kind == NativeWikiNamespaceNHandoffRecord {
			if err := add(5, v.Source); err != nil {
				return err
			}
		}
	}
	return nil
}

// NativeDefaultLegacyCopyPlan is the fixed sealed measurement plan for one
// original+fork copy. It is bound to the exact binding, original stamp, fork
// version (nativeVersion/nativeEpoch), fork flags and shape (per-map sizes)
// and carries the bounded non-allocating count/bytes measurement. A plan is
// valid only while every bound field is unchanged; it carries no observation
// or authority. The zero value is never valid.
type NativeDefaultLegacyCopyPlan struct {
	self       *NativeDefaultLegacyCopyPlan
	binding    *NativeDefaultLegacyObservationBinding
	stamp      nativeDefaultLegacyStamp
	forkVer    uint64
	forkEpoch  uint64
	forkFlags  uint8
	shape      [7]uint64
	count      uint64
	bytes      uint64
	consumed   bool
	identities []NativeWikiNamespaceD1Identity
}

func legacyDataShape(d nativeDefaultLegacyData) [7]uint64 {
	return [7]uint64{uint64(len(d.bindings)), uint64(len(d.kb)), uint64(len(d.metadata)), uint64(len(d.documents)), uint64(len(d.handoffs)), uint64(len(d.assets)), uint64(len(d.wiki))}
}

func legacyForkFlags(conflict, excluded bool) uint8 {
	var f uint8
	if conflict {
		f |= 1
	}
	if excluded {
		f |= 2
	}
	return f
}

// MeasureD1CopyPlan performs a non-allocating measurement under the original
// and fork owners' locks and returns a sealed plan bound to the exact current
// original stamp, fork version/epoch/flags and map shape. It never allocates
// maps or slices beyond the fixed plan value.
func (b *NativeDefaultLegacyObservationBinding) MeasureD1CopyPlan() (plan *NativeDefaultLegacyCopyPlan, err error) {
	if b == nil || b.original == nil || b.fork == nil {
		return nil, ErrNativeWikiNamespaceD1
	}
	// Hold the original lock across the fork lock and the entire
	// non-allocating measurement so the borrowed fork maps cannot change
	// while they are inspected (fixed lock order original -> fork).
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	if err := b.checkLocked(); err != nil {
		return nil, err
	}
	if b.original.assetConflict || b.original.excluded {
		return nil, ErrLegacySourceRestricted
	}
	originalStamp := b.original.nativeDefaultStampLocked()
	original := nativeDefaultLegacyData{bindings: b.originalData.bindings, kb: b.originalData.kb, metadata: b.originalData.metadata, documents: b.originalData.documents, handoffs: b.originalData.handoffs, assets: b.originalData.assets, wiki: b.originalData.wiki}
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	fork := nativeDefaultLegacyData{bindings: b.fork.nativeBindings, kb: b.fork.kb, metadata: b.fork.metadata, documents: b.fork.documents, handoffs: b.fork.handoffs, assets: b.fork.assetVersions, wiki: b.fork.wikiMetadata}
	forkVer, forkEpoch := b.fork.nativeVersion, b.fork.nativeEpoch
	forkFlags := legacyForkFlags(b.fork.assetConflict, b.fork.excluded)
	if len(b.fork.wikiMetadata) != 0 || b.fork.nativeReservation != b && b.fork.nativeReservation != nil {
		return nil, ErrNativeWikiNamespaceD1
	}
	if b.fork.assetConflict || b.fork.excluded {
		return nil, ErrLegacySourceRestricted
	}
	// Measurement happens entirely while both owner locks are held.
	return buildD1CopyPlanLocked(b, originalStamp, forkVer, forkEpoch, forkFlags, original, fork)
}

// buildD1CopyPlanLocked inspects the borrowed owner maps while the caller
// holds the original->fork lock pair; it never allocates map/slice copies.
func buildD1CopyPlanLocked(b *NativeDefaultLegacyObservationBinding, originalStamp nativeDefaultLegacyStamp, forkVer, forkEpoch uint64, forkFlags uint8, original, fork nativeDefaultLegacyData) (*NativeDefaultLegacyCopyPlan, error) {
	var count, bytes uint64
	inspect := func(d nativeDefaultLegacyData) {
		count += uint64(len(d.bindings) + len(d.kb) + len(d.metadata) + len(d.documents) + len(d.handoffs) + len(d.assets) + len(d.wiki))
		for k, v := range d.bindings {
			bytes += uint64(len(k.ID) + len(k.KB) + len(v.ID) + len(v.KB) + len(v.Owner) + len(v.Source) + len(v.Attempt) + len(v.Manifest) + len(v.FileHash))
		}
		for k := range d.kb {
			bytes += uint64(len(k))
		}
		for k := range d.metadata {
			bytes += uint64(len(k))
		}
		for k, v := range d.documents {
			bytes += uint64(len(k) + len(v))
		}
		for k, v := range d.handoffs {
			bytes += uint64(len(k) + len(v))
		}
		for k, v := range d.assets {
			bytes += uint64(len(k) + len(v.KBID))
		}
	}
	inspect(original)
	inspect(fork)
	if count > 4096 || bytes > 32<<20 {
		return nil, ErrLegacySourceRestricted
	}
	total := [7]uint64{}
	os, fs := legacyDataShape(original), legacyDataShape(fork)
	for i := 0; i < 7; i++ {
		total[i] = os[i] + fs[i]
	}
	// Fixed bounded affected-identity descriptor: every typed union identity
	// (KB kind 1, document/asset/handoff kind 2) for both original and fork
	// inputs. Built under the held owners' locks from the same maps measured
	// above; existing keys may duplicate and are bounded at 4096 entries and
	// 256 bytes per ID. It is a descriptor, not a reservation.
	identities := make([]NativeWikiNamespaceD1Identity, 0, 64)
	addID := func(kind uint8, id string) bool {
		if id == "" || len(id) > 256 || len(identities) >= 4096 {
			return false
		}
		identities = append(identities, NativeWikiNamespaceD1Identity{Kind: kind, ID: id})
		return true
	}
	for _, d := range []nativeDefaultLegacyData{original, fork} {
		for kb := range d.kb {
			if !addID(1, kb) {
				return nil, ErrLegacySourceRestricted
			}
		}
		for kb := range d.metadata {
			if !addID(1, kb) {
				return nil, ErrLegacySourceRestricted
			}
		}
		for id, kb := range d.documents {
			if !addID(2, id) || !addID(1, kb) {
				return nil, ErrLegacySourceRestricted
			}
		}
		for id, kb := range d.handoffs {
			if !addID(2, id) || !addID(1, kb) {
				return nil, ErrLegacySourceRestricted
			}
		}
		for id, v := range d.assets {
			if !addID(2, id) || !addID(1, v.KBID) {
				return nil, ErrLegacySourceRestricted
			}
		}
		for key, v := range d.bindings {
			if !addID(2, v.ID) || !addID(1, v.KB) {
				return nil, ErrLegacySourceRestricted
			}
			if key.Kind == NativeWikiNamespaceNHandoffRecord && v.Source != "" {
				if !addID(2, v.Source) {
					return nil, ErrLegacySourceRestricted
				}
			}
		}
	}
	sort.Slice(identities, func(i, j int) bool {
		if identities[i].Kind != identities[j].Kind {
			return identities[i].Kind < identities[j].Kind
		}
		if identities[i].ID != identities[j].ID {
			return identities[i].ID < identities[j].ID
		}
		return identities[i].Tenant < identities[j].Tenant
	})
	p := &NativeDefaultLegacyCopyPlan{binding: b, stamp: originalStamp, forkVer: forkVer, forkEpoch: forkEpoch, forkFlags: forkFlags, shape: total, count: count, bytes: bytes, identities: identities}
	p.self = p
	return p, nil
}

// VerifyD1CopyPlan re-measures under the owners' locks and requires the
// complete bound package (original stamp, fork version/epoch/flags, shape and
// measured count/bytes) to equal the plan exactly. Any drift, including an
// equal-count/equal-length replacement or a byte-size change, refuses.
func (b *NativeDefaultLegacyObservationBinding) VerifyD1CopyPlan(p *NativeDefaultLegacyCopyPlan) error {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b || p.consumed {
		return ErrNativeWikiNamespaceD1
	}
	// Check and re-measure entirely under the original -> fork lock pair; the
	// borrowed fork maps are never inspected after unlocking.
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	if err := b.checkLocked(); err != nil {
		return err
	}
	if b.original.assetConflict || b.original.excluded {
		return ErrLegacySourceRestricted
	}
	if b.original.nativeDefaultStampLocked() != p.stamp {
		return ErrNativeWikiNamespaceD1
	}
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	if b.fork.nativeVersion != p.forkVer || b.fork.nativeEpoch != p.forkEpoch || legacyForkFlags(b.fork.assetConflict, b.fork.excluded) != p.forkFlags || len(b.fork.wikiMetadata) != 0 {
		return ErrLegacySourceRestricted
	}
	if b.fork.assetConflict || b.fork.excluded {
		return ErrLegacySourceRestricted
	}
	original := nativeDefaultLegacyData{bindings: b.originalData.bindings, kb: b.originalData.kb, metadata: b.originalData.metadata, documents: b.originalData.documents, handoffs: b.originalData.handoffs, assets: b.originalData.assets, wiki: b.originalData.wiki}
	fork := nativeDefaultLegacyData{bindings: b.fork.nativeBindings, kb: b.fork.kb, metadata: b.fork.metadata, documents: b.fork.documents, handoffs: b.fork.handoffs, assets: b.fork.assetVersions, wiki: b.fork.wikiMetadata}
	os, fs := legacyDataShape(original), legacyDataShape(fork)
	for i := 0; i < 7; i++ {
		if os[i]+fs[i] != p.shape[i] {
			return ErrNativeWikiNamespaceD1
		}
	}
	if nativeDataCopyBytes(original)+nativeDataCopyBytes(fork) != p.bytes || os[0]+os[1]+os[2]+os[3]+os[4]+os[5]+os[6]+fs[0]+fs[1]+fs[2]+fs[3]+fs[4]+fs[5]+fs[6] != p.count {
		return ErrNativeWikiNamespaceD1
	}
	rebuilt, err := buildD1CopyPlanLocked(b, p.stamp, p.forkVer, p.forkEpoch, p.forkFlags, original, fork)
	if err != nil {
		return err
	}
	if len(rebuilt.identities) != len(p.identities) {
		return ErrNativeWikiNamespaceD1
	}
	for i := range rebuilt.identities {
		if rebuilt.identities[i] != p.identities[i] {
			return ErrNativeWikiNamespaceD1
		}
	}
	return nil
}

// ConsumeD1CopyPlan verifies the plan and atomically marks it consumed under
// the plan's binding lock. A plan can be consumed at most once.
func (b *NativeDefaultLegacyObservationBinding) ConsumeD1CopyPlan(p *NativeDefaultLegacyCopyPlan) error {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b {
		return ErrNativeWikiNamespaceD1
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	if err := b.checkLocked(); err != nil {
		return err
	}
	if b.original.assetConflict || b.original.excluded {
		return ErrLegacySourceRestricted
	}
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	if b.fork.assetConflict || b.fork.excluded {
		return ErrLegacySourceRestricted
	}
	if p.consumed || b.original.nativeDefaultStampLocked() != p.stamp ||
		b.fork.nativeVersion != p.forkVer || b.fork.nativeEpoch != p.forkEpoch || legacyForkFlags(b.fork.assetConflict, b.fork.excluded) != p.forkFlags || len(b.fork.wikiMetadata) != 0 {
		return ErrNativeWikiNamespaceD1
	}
	p.consumed = true
	return nil
}

// Count returns the planned entry count; Bytes returns the planned copy bytes.
func (p *NativeDefaultLegacyCopyPlan) Count() uint64 {
	if p == nil {
		return 0
	}
	return p.count
}

// AffectedIdentities returns a copy of the sealed bounded affected-identity
// descriptor. It grants no authority and is bounded to 4096 entries.
func (p *NativeDefaultLegacyCopyPlan) AffectedIdentities() []NativeWikiNamespaceD1Identity {
	if p == nil || len(p.identities) == 0 {
		return nil
	}
	return append([]NativeWikiNamespaceD1Identity(nil), p.identities...)
}

// ShapeForTest returns the frozen per-map shape. Test telemetry only.
func (p *NativeDefaultLegacyCopyPlan) ShapeForTest() [7]uint64 {
	if p == nil {
		return [7]uint64{}
	}
	return p.shape
}

// ConsumedForTest reports whether the plan was consumed. Test telemetry only.
func (p *NativeDefaultLegacyCopyPlan) ConsumedForTest() bool { return p != nil && p.consumed }

func (p *NativeDefaultLegacyCopyPlan) Bytes() uint64 {
	if p == nil {
		return 0
	}
	return p.bytes
}

// CloneUnderPlan consumes the sealed plan and materializes the exact
// original+fork union snapshot while holding both owners' locks (original then
// fork, the fixed lock order). Every bound field is re-checked under the same
// locks that protect the clone; no fresh separate snapshot is taken after
// validation. The returned data is the exact union copy the builder uses.
func (b *NativeDefaultLegacyObservationBinding) CloneUnderPlan(p *NativeDefaultLegacyCopyPlan) (nativeDefaultLegacyData, error) {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b {
		return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
	}
	// The entire plan claim/validation/clone is one critical section under
	// the original -> fork lock pair. No consumer can observe a consumed plan
	// outside this section; the consumed flag is claimed only after all
	// checks succeed and before allocation, with no unlock window.
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	if err := b.checkLocked(); err != nil {
		return nativeDefaultLegacyData{}, err
	}
	if b.original.assetConflict || b.original.excluded {
		return nativeDefaultLegacyData{}, ErrLegacySourceRestricted
	}
	if p.consumed || b.original.nativeDefaultStampLocked() != p.stamp {
		return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
	}
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	if b.fork.nativeVersion != p.forkVer || b.fork.nativeEpoch != p.forkEpoch || legacyForkFlags(b.fork.assetConflict, b.fork.excluded) != p.forkFlags || len(b.fork.wikiMetadata) != 0 {
		return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
	}
	if b.fork.assetConflict || b.fork.excluded {
		return nativeDefaultLegacyData{}, ErrLegacySourceRestricted
	}
	fork := nativeDefaultLegacyData{bindings: b.fork.nativeBindings, kb: b.fork.kb, metadata: b.fork.metadata, documents: b.fork.documents, handoffs: b.fork.handoffs, assets: b.fork.assetVersions, wiki: b.fork.wikiMetadata}
	os, fs := legacyDataShape(b.originalData), legacyDataShape(fork)
	for i := 0; i < 7; i++ {
		if os[i]+fs[i] != p.shape[i] {
			return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
		}
	}
	originalCopy := nativeDefaultLegacyData{bindings: b.originalData.bindings, kb: b.originalData.kb, metadata: b.originalData.metadata, documents: b.originalData.documents, handoffs: b.originalData.handoffs, assets: b.originalData.assets, wiki: b.originalData.wiki}
	if nativeDataCopyBytes(originalCopy)+nativeDataCopyBytes(fork) != p.bytes || uint64(len(b.originalData.bindings)+len(b.originalData.kb)+len(b.originalData.metadata)+len(b.originalData.documents)+len(b.originalData.handoffs)+len(b.originalData.assets)+len(b.originalData.wiki)+len(fork.bindings)+len(fork.kb)+len(fork.metadata)+len(fork.documents)+len(fork.handoffs)+len(fork.assets)+len(fork.wiki)) != p.count {
		return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
	}
	// Identity descriptor parity: the sealed affected-identity set must still
	// describe the current union before any clone allocation.
	recheck, err := buildD1CopyPlanLocked(b, p.stamp, p.forkVer, p.forkEpoch, p.forkFlags, originalCopy, fork)
	if err != nil {
		return nativeDefaultLegacyData{}, err
	}
	if len(recheck.identities) != len(p.identities) {
		return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
	}
	for i := range recheck.identities {
		if recheck.identities[i] != p.identities[i] {
			return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
		}
	}
	// Claim the one-use plan atomically inside the same lock window before
	// the first allocation of the union clone.
	p.consumed = true
	union, err := nativeDefaultUnion(b.originalData, fork)
	if err != nil {
		return nativeDefaultLegacyData{}, err
	}
	if len(union.wiki) != 0 {
		return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
	}
	return union, nil
}

func nativeDataCopyBytes(d nativeDefaultLegacyData) (bytes uint64) {
	for k, v := range d.bindings {
		bytes += uint64(len(k.ID) + len(k.KB) + len(v.ID) + len(v.KB) + len(v.Owner) + len(v.Source) + len(v.Attempt) + len(v.Manifest) + len(v.FileHash))
	}
	for k := range d.kb {
		bytes += uint64(len(k))
	}
	for k := range d.metadata {
		bytes += uint64(len(k))
	}
	for k, v := range d.documents {
		bytes += uint64(len(k) + len(v))
	}
	for k, v := range d.handoffs {
		bytes += uint64(len(k) + len(v))
	}
	for k, v := range d.assets {
		bytes += uint64(len(k) + len(v.KBID))
	}
	return bytes
}

// Inspect before the existing union/scratch/merge map allocations. The count
// covers both inputs; duplicate keys deliberately retain their copy charge.
func (b *NativeDefaultLegacyObservationBinding) D1CopyFootprint() (count, bytes uint64, err error) {
	if b == nil || b.fork == nil {
		return 0, 0, ErrNativeWikiNamespaceD1
	}
	if err = b.Check(); err != nil {
		return
	}
	inspect := func(d nativeDefaultLegacyData) {
		count += uint64(len(d.bindings) + len(d.kb) + len(d.metadata) + len(d.documents) + len(d.handoffs) + len(d.assets) + len(d.wiki))
		for k, v := range d.bindings {
			bytes += uint64(len(k.ID) + len(k.KB) + len(v.ID) + len(v.KB) + len(v.Owner) + len(v.Source) + len(v.Attempt) + len(v.Manifest) + len(v.FileHash))
		}
		for k := range d.kb {
			bytes += uint64(len(k))
		}
		for k := range d.metadata {
			bytes += uint64(len(k))
		}
		for k, v := range d.documents {
			bytes += uint64(len(k) + len(v))
		}
		for k, v := range d.handoffs {
			bytes += uint64(len(k) + len(v))
		}
		for k, v := range d.assets {
			bytes += uint64(len(k) + len(v.KBID))
		}
	}
	inspect(b.originalData)
	b.fork.mu.Lock()
	// Borrow the maps only under their real data-owner lock; do not clone here.
	inspect(nativeDefaultLegacyData{bindings: b.fork.nativeBindings, kb: b.fork.kb, metadata: b.fork.metadata, documents: b.fork.documents, handoffs: b.fork.handoffs, assets: b.fork.assetVersions, wiki: b.fork.wikiMetadata})
	if len(b.fork.wikiMetadata) != 0 {
		err = ErrNativeWikiNamespaceD1
	}
	b.fork.mu.Unlock()
	return
}

func (s *legacyReadScope) nativeDefaultStampLocked() nativeDefaultLegacyStamp {
	return nativeDefaultLegacyStamp{s.nativeVersion, s.nativeEpoch, s.assetConflict, s.excluded}
}

func (s *legacyReadScope) nativeDefaultDataLocked() nativeDefaultLegacyData {
	return nativeDefaultLegacyData{maps.Clone(s.nativeBindings), maps.Clone(s.kb), maps.Clone(s.metadata), maps.Clone(s.documents), maps.Clone(s.handoffs), maps.Clone(s.assetVersions), maps.Clone(s.wikiMetadata)}
}

func (d nativeDefaultLegacyData) scope() *legacyReadScope {
	return &legacyReadScope{nativeBindings: maps.Clone(d.bindings), kb: maps.Clone(d.kb), metadata: maps.Clone(d.metadata), documents: maps.Clone(d.documents), handoffs: maps.Clone(d.handoffs), assetVersions: maps.Clone(d.assets), wikiMetadata: maps.Clone(d.wiki)}
}

func (d nativeDefaultLegacyData) bounded() bool {
	// N1 is post-material accounting only, not D's pre-hydration byte bound.
	return len(d.bindings)+len(d.kb)+len(d.metadata)+len(d.documents)+len(d.handoffs)+len(d.assets)+len(d.wiki) <= 4096
}

func ReserveNativeDefaultLegacyObservations(ctx context.Context) (*NativeDefaultLegacyObservationBinding, error) {
	if ctx == nil {
		return nil, ErrLegacySourceRestricted
	}
	s, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok || s == nil {
		return nil, ErrLegacySourceRestricted
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nativeReservation != nil || s.assetConflict || s.excluded {
		return nil, ErrLegacySourceRestricted
	}
	d := s.nativeDefaultDataLocked()
	if !d.bounded() {
		return nil, ErrLegacySourceRestricted
	}
	b := &NativeDefaultLegacyObservationBinding{original: s, stamp: s.nativeDefaultStampLocked(), originalData: d, active: true}
	s.nativeTracked = true
	s.nativeReservation = b
	return b, nil
}

func (b *NativeDefaultLegacyObservationBinding) checkLocked() error {
	if b == nil || !b.active || b.original == nil || b.original.nativeReservation != b || b.original.nativeDefaultStampLocked() != b.stamp {
		return ErrLegacySourceRestricted
	}
	return nil
}

func (b *NativeDefaultLegacyObservationBinding) Check() error {
	if b == nil || b.original == nil {
		return ErrLegacySourceRestricted
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	return b.checkLocked()
}

func (b *NativeDefaultLegacyObservationBinding) Fork(ctx context.Context) (context.Context, error) {
	if ctx == nil || b == nil || b.original == nil || ctx.Value(legacyReadScopeContextKey) != b.original {
		return nil, ErrLegacySourceRestricted
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	if err := b.checkLocked(); err != nil {
		return nil, err
	}
	if b.fork != nil {
		return nil, ErrLegacySourceRestricted
	}
	b.fork = b.originalData.scope()
	b.fork.nativeTracked = true
	return context.WithValue(ctx, legacyReadScopeContextKey, b.fork), nil
}

func nativeDefaultUnion(a, b nativeDefaultLegacyData) (nativeDefaultLegacyData, error) {
	out := a.scope()
	d := out.nativeDefaultDataLocked()
	for k, v := range b.bindings {
		if old, exists := d.bindings[k]; exists && old != v {
			return nativeDefaultLegacyData{}, ErrAssetTaskSuperseded
		}
		if d.bindings == nil {
			d.bindings = map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding{}
		}
		d.bindings[k] = v
	}
	for k, v := range b.kb {
		d.kb[k] = v
	}
	for k, v := range b.metadata {
		if d.metadata == nil {
			d.metadata = map[string]bool{}
		}
		d.metadata[k] = v
	}
	for k, v := range b.documents {
		if old, ok := d.documents[k]; ok && old != v {
			return nativeDefaultLegacyData{}, ErrAssetTaskSuperseded
		}
		if d.documents == nil {
			d.documents = map[string]string{}
		}
		d.documents[k] = v
	}
	for k, v := range b.handoffs {
		if old, ok := d.handoffs[k]; ok && old != v {
			return nativeDefaultLegacyData{}, ErrAssetTaskSuperseded
		}
		if d.handoffs == nil {
			d.handoffs = map[string]string{}
		}
		d.handoffs[k] = v
	}
	for k, v := range b.assets {
		if old, ok := d.assets[k]; ok && old != v {
			return nativeDefaultLegacyData{}, ErrAssetTaskSuperseded
		}
		if d.assets == nil {
			d.assets = map[string]assetReadVersion{}
		}
		d.assets[k] = v
	}
	for k, v := range b.wiki {
		if old, ok := d.wiki[k]; ok && old != v {
			return nativeDefaultLegacyData{}, ErrAssetTaskSuperseded
		}
		if d.wiki == nil {
			d.wiki = map[string]wikiMetadataObservation{}
		}
		d.wiki[k] = v
	}
	if !d.bounded() {
		return nativeDefaultLegacyData{}, ErrLegacySourceRestricted
	}
	return d, nil
}

// CheckReleased is called only after the access owner confirms raw release.
// It creates scratch observation maps and never records new facts in original.
func (b *NativeDefaultLegacyObservationBinding) CheckReleased(root *gorm.DB, ctx context.Context) error {
	if err := b.Check(); err != nil {
		return err
	}
	if root == nil || ctx == nil || ctx.Value(legacyReadScopeContextKey) != b.original || b.fork == nil {
		return ErrLegacySourceRestricted
	}
	b.fork.mu.Lock()
	d := b.fork.nativeDefaultDataLocked()
	bad := b.fork.assetConflict || b.fork.excluded
	b.fork.mu.Unlock()
	if bad {
		return ErrLegacySourceRestricted
	}
	union, err := nativeDefaultUnion(b.originalData, d)
	if err != nil {
		return err
	}
	scratch := union.scope()
	checkContext := context.WithValue(ctx, legacyReadScopeContextKey, scratch)
	m, _ := root.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if m != nil && m.d1 != 0 {
		if err := CheckNativeWikiNamespaceNEnrollment(root, m.inventory); err != nil {
			return err
		}
		if m.legacy != b.fork || m.d1 != NativeWikiNamespaceD1PhasePrefix && m.d1 != NativeWikiNamespaceD1PhaseFresh || len(union.wiki) != 0 {
			return ErrNativeWikiNamespaceD1
		}
		copy := *m
		copy.legacy, copy.d1Origin, copy.d1Released, copy.d1ReleasedData = scratch, m, b, &union
		checkContext = context.WithValue(context.WithValue(root.Statement.Context, legacyReadScopeContextKey, scratch), nativeNContextKey{}, &copy)
	}

	check := root.WithContext(checkContext)
	for key, binding := range union.bindings {
		if key.Kind == NativeWikiNamespaceNKBRecord || key.Kind == NativeWikiNamespaceNPrivateRecord {
			owner, err := PrivateKBOwner(check, binding.KB)
			if err != nil {
				return err
			}
			if owner != binding.Owner {
				return ErrAssetTaskSuperseded
			}
		}
	}
	if err := CheckLegacyReadScope(check); err != nil {
		return err
	}
	return b.Check()
}

// Pure membership check against the actual captured original+fork union. The
// owner additionally checks the exact pool, binding, phase and call state.
func CheckNativeWikiNamespaceD1ReleasedTerminal(db *gorm.DB, b *NativeDefaultLegacyObservationBinding, kind NativeWikiNamespaceD1Released, id, kb string) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || b == nil {
		return ErrNativeWikiNamespaceD1
	}
	if err := b.Check(); err != nil {
		return err
	}
	m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if m == nil || m.d1Released != b || m.d1ReleasedData == nil || m.d1Origin == nil || m.d1Origin.legacy != b.fork || m.legacy != db.Statement.Context.Value(legacyReadScopeContextKey) || len(m.d1ReleasedData.wiki) != 0 {
		return ErrNativeWikiNamespaceD1
	}
	d := m.d1ReleasedData
	allowed := false
	switch kind {
	case NativeWikiNamespaceD1ReleasedOwner:
		for key, v := range d.bindings {
			if (key.Kind == NativeWikiNamespaceNKBRecord || key.Kind == NativeWikiNamespaceNPrivateRecord) && v.KB == kb && id == "" {
				allowed = true
				break
			}
		}
	case NativeWikiNamespaceD1ReleasedAssets:
		allowed = id == "" && kb == "" && len(d.assets) != 0
	case NativeWikiNamespaceD1ReleasedSource:
		allowed = id != "" && (d.documents[id] == kb || d.handoffs[id] == kb) || id == "" && d.kb[kb]
	case NativeWikiNamespaceD1ReleasedHandoff:
		allowed = id != "" && d.handoffs[id] == kb
	case NativeWikiNamespaceD1ReleasedPrivate:
		allowed = id == "" && (d.kb[kb] || d.metadata[kb])
	case NativeWikiNamespaceD1ReleasedAlive:
		allowed = id == "" && d.metadata[kb]
	case NativeWikiNamespaceD1ReleasedInvalid, NativeWikiNamespaceD1ReleasedDenied:
		allowed = id == "" && kb == "" && len(d.kb) != 0
	}
	if !allowed {
		return ErrNativeWikiNamespaceD1
	}
	return nil
}

type NativeDefaultLegacyPreparedMerge struct {
	mu        sync.Mutex
	binding   *NativeDefaultLegacyObservationBinding
	data      nativeDefaultLegacyData
	next      uint64
	locked    bool
	applied   bool
	committed bool
	claimed   bool
	forkStamp nativeDefaultLegacyStamp
}

// ClaimPrepared reserves the single commit right on this prepared merge. It
// returns false if the merge is not locked, already applied, already
// committed, or already claimed by another commit. Claimed state is protected
// by the prepared mutex and is cleared by FinishPrepared/Abort*.
func (p *NativeDefaultLegacyPreparedMerge) ClaimPrepared() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.locked || p.applied || p.committed || p.claimed {
		return false
	}
	p.claimed = true
	return true
}

// PreparedLocked reports whether the prepared merge still holds its legacy
// reservation lock and has not been committed or aborted. The state is
// guarded by the prepared value's own mutex, so concurrent callers cannot
// read a half-updated state as authority.
func (p *NativeDefaultLegacyPreparedMerge) PreparedLocked() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.locked && !p.applied && !p.committed
}

// Called under Web observedMu. Lock order is ALWAYS Web -> Legacy; this type
// invokes no access code/callback/DB and exposes no read or approval capability.
func PrepareNativeNamespaceLegacyUnion(b *NativeDefaultLegacyObservationBinding) (*NativeDefaultLegacyPreparedMerge, error) {
	if b == nil || b.original == nil || b.fork == nil {
		return nil, ErrLegacySourceRestricted
	}
	b.fork.mu.Lock()
	fork := b.fork.nativeDefaultDataLocked()
	forkStamp := b.fork.nativeDefaultStampLocked()
	bad := b.fork.assetConflict || b.fork.excluded
	b.fork.mu.Unlock()
	if bad {
		return nil, ErrLegacySourceRestricted
	}
	union, err := nativeDefaultUnion(b.originalData, fork)
	if err != nil {
		return nil, err
	}
	if err = b.Check(); err != nil {
		return nil, err
	}
	next := b.stamp.version
	additions := nativeNewKeys(union.kb, b.originalData.kb) + nativeNewKeys(union.metadata, b.originalData.metadata) + nativeNewKeys(union.documents, b.originalData.documents) + nativeNewKeys(union.handoffs, b.originalData.handoffs) + nativeNewKeys(union.assets, b.originalData.assets) + nativeNewKeys(union.wiki, b.originalData.wiki) + nativeNewKeys(union.bindings, b.originalData.bindings)
	if uint64(additions) > ^uint64(0)-next {
		return nil, ErrLegacySourceRestricted
	}
	next += uint64(additions)
	return &NativeDefaultLegacyPreparedMerge{binding: b, data: union, next: next, forkStamp: forkStamp}, nil
}

// Apply contains only non-failing assignments; access installs its preallocated
// Web union before FinishPrepared releases either reservation/lock.
func (p *NativeDefaultLegacyPreparedMerge) ApplyPrepared() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.locked || p.applied || p.committed {
		return
	}
	p.applied = true
	s := p.binding.original
	s.nativeBindings = p.data.bindings
	s.kb = p.data.kb
	s.metadata = p.data.metadata
	s.documents = p.data.documents
	s.handoffs = p.data.handoffs
	s.assetVersions = p.data.assets
	s.wikiMetadata = p.data.wiki
	s.nativeVersion = p.next
}

func (p *NativeDefaultLegacyPreparedMerge) FinishPrepared() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.locked {
		p.mu.Unlock()
		return
	}
	if p.applied {
		p.committed = true
	}
	p.claimed = false
	p.binding.original.nativeReservation = nil
	p.binding.active = false
	p.locked = false
	p.mu.Unlock()
	p.binding.original.mu.Unlock()
}

// AbortCommittedPrepared is called only if an unexpected panic occurs after
// ApplyPrepared but before FinishPrepared committed the legacy mutation. It
// restores every observation map and the native version stamp to the exact
// pre-merge snapshot, then releases the legacy lock. It is a no-op once the
// merge was committed by FinishPrepared.
func (p *NativeDefaultLegacyPreparedMerge) AbortCommittedPrepared() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.locked || p.committed {
		p.mu.Unlock()
		return
	}
	if p.applied {
		s := p.binding.original
		s.nativeBindings = p.binding.originalData.bindings
		s.kb = p.binding.originalData.kb
		s.metadata = p.binding.originalData.metadata
		s.documents = p.binding.originalData.documents
		s.handoffs = p.binding.originalData.handoffs
		s.assetVersions = p.binding.originalData.assets
		s.wikiMetadata = p.binding.originalData.wiki
		s.nativeVersion = p.binding.stamp.version
		p.applied = false
	}
	p.claimed = false
	p.binding.original.nativeReservation = nil
	p.binding.active = false
	p.locked = false
	p.mu.Unlock()
	p.binding.original.mu.Unlock()
}

func (p *NativeDefaultLegacyPreparedMerge) AbortPrepared() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.locked || p.committed {
		p.mu.Unlock()
		return
	}
	p.locked = false
	p.claimed = false
	p.mu.Unlock()
	p.binding.original.mu.Unlock()
}

func (b *NativeDefaultLegacyObservationBinding) Abort() {
	if b == nil || b.original == nil {
		return
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	if b.active && b.original.nativeReservation == b {
		b.original.nativeReservation = nil
		b.active = false
	}
}

func PrepareNativeNamespaceLegacyMerge(p *NativeDefaultLegacyPreparedMerge) error {
	if p == nil {
		return ErrLegacySourceRestricted
	}
	// Read mutable prepared state under its own mutex; lock order is always
	// original (legacy) -> prepared.mu, never the inverse.
	p.mu.Lock()
	claimed := p.locked || p.applied || p.committed || p.claimed
	b, forkStamp := p.binding, p.forkStamp
	p.mu.Unlock()
	if claimed || b == nil {
		return ErrLegacySourceRestricted
	}
	b.fork.mu.Lock()
	valid := b.fork.nativeDefaultStampLocked() == forkStamp
	b.fork.mu.Unlock()
	if !valid {
		return ErrLegacySourceRestricted
	}
	b.original.mu.Lock()
	if err := b.checkLocked(); err != nil {
		b.original.mu.Unlock()
		return err
	}
	p.mu.Lock()
	if p.locked || p.applied || p.committed || p.claimed {
		p.mu.Unlock()
		b.original.mu.Unlock()
		return ErrLegacySourceRestricted
	}
	p.locked = true
	p.mu.Unlock()
	return nil
}

func (s *legacyReadScope) nativeMutationLocked() {
	if s.nativeVersion == ^uint64(0) {
		s.assetConflict = true
		s.excluded = true
		s.nativeFailureLocked()
		return
	}
	s.nativeVersion++
}

func (s *legacyReadScope) nativeFailureLocked() {
	if s.nativeEpoch < ^uint64(0) {
		s.nativeEpoch++
	}
	if s.nativeEpoch == ^uint64(0) {
		s.assetConflict = true
	}
}

func (b *NativeDefaultLegacyObservationBinding) CheckOrigin(ctx context.Context) error {
	if b == nil || ctx == nil || ctx.Value(legacyReadScopeContextKey) != b.original {
		return ErrLegacySourceRestricted
	}
	return b.Check()
}

func nativeNewKeys[K comparable, V any](current, old map[K]V) int {
	count := 0
	for key := range current {
		if _, exists := old[key]; !exists {
			count++
		}
	}
	return count
}

func (s *legacyReadScope) nativeStringConflictLocked(kind NativeWikiNamespaceNObservation, id, old, kb string) {
	s.assetConflict = true
	s.nativeFailureLocked()
	if s.nativeConflicts == nil {
		s.nativeConflicts = map[nativeDefaultLegacyBindingKey]nativeDefaultLegacyConflict{}
	}
	key := nativeDefaultLegacyBindingKey{Kind: kind, ID: id}
	if _, exists := s.nativeConflicts[key]; !exists {
		s.nativeConflicts[key] = nativeDefaultLegacyConflict{NativeWikiNamespaceNBinding{ID: id, KB: old}, NativeWikiNamespaceNBinding{ID: id, KB: kb}}
	}
}

func (b *NativeDefaultLegacyObservationBinding) Quarantine() {
	if b == nil || b.original == nil {
		return
	}
	b.original.mu.Lock()
	if b.active && b.original.nativeReservation == b {
		b.original.excluded = true
		b.original.assetConflict = true
		b.original.nativeFailureLocked()
	}
	b.original.mu.Unlock()
}
