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
	self            *NativeDefaultLegacyCopyPlan
	binding         *NativeDefaultLegacyObservationBinding
	stamp           nativeDefaultLegacyStamp
	forkVer         uint64
	forkEpoch       uint64
	forkFlags       uint8
	shape           [7]uint64
	count           uint64
	bytes           uint64
	unionShape      [7]uint64
	unionCount      uint64
	consumed        bool
	descriptorBound bool
	identities      []NativeWikiNamespaceD1Identity
}

// Fixed working-copy recipe for the sealed plan protocol. The production
// caller first performs a non-allocating scalar measurement, then reserves
// this documented scalar worst case from the parent ledger BEFORE the first
// descriptor allocation (BindD1CopyDescriptor). Later full validations in
// VerifyD1CopyPlan and CloneUnderPlan rebuild the same bounded descriptor
// under the owner locks; three descriptor buffers plus three dedupe maps
// cover Bind, Verify and Clone. Every buffer is preallocated at the fixed
// 4096 ceiling (no append growth). The 48-byte identity slot allowance covers
// the 32-byte NativeWikiNamespaceD1Identity slice element with margin. The
// 128-byte dedupe slot allowance covers the pinned Go 1.26.11 amd64 runtime's
// requested Swiss-map cost (~82.1 bytes/requested entry: 40-byte key slot due
// to trailing zero-size element rounding, eager 4096-hint capacity of eight
// 1024-slot tables = eight 41,984-byte group arrays, map/table/directory
// headers) as well as its 8 KiB span-rounded cost (~96.1 bytes/entry); it is
// a reservation allowance, not a claim about total Go/RSS memory. A fixed
// 4096-byte plan/header allowance covers headers. Maximum live buffers: 3
// descriptor tables + 3 dedupe maps (sequential, never more than one live at a
// time per call because each is released before the next step), cumulative at
// most 3 per walk. The total 2,166,784-byte reservation stays inside the
// unchanged 32 MiB encoded cap.
const (
	D1CopyPlanMaxIdentities       = 4096
	D1CopyPlanDescriptorSlotBytes = 48
	D1CopyPlanDedupeSlotBytes     = 128
	D1CopyPlanDescriptorBuffers   = 3
	D1CopyPlanWorkingBytes        = uint64(D1CopyPlanDescriptorBuffers)*uint64(D1CopyPlanMaxIdentities)*(D1CopyPlanDescriptorSlotBytes+D1CopyPlanDedupeSlotBytes) + 4096
)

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

// measureD1CopyPlanLocked performs the complete non-allocating scalar
// measurement under the original -> fork locks held by the caller. It never
// allocates slices, maps or descriptor storage.
func measureD1CopyPlanLocked(b *NativeDefaultLegacyObservationBinding, originalStamp nativeDefaultLegacyStamp, forkVer, forkEpoch uint64, forkFlags uint8, original, fork nativeDefaultLegacyData) (*NativeDefaultLegacyCopyPlan, error) {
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
	// Physical copy footprint is charged fully (never refunded or capped
	// against the logical union): all original and fork entries are copied
	// into the union maps.
	if bytes > 32<<20 {
		return nil, ErrLegacySourceRestricted
	}
	total := [7]uint64{}
	os, fs := legacyDataShape(original), legacyDataShape(fork)
	for i := 0; i < 7; i++ {
		total[i] = os[i] + fs[i]
	}
	// Logical merged union cardinality, computed non-allocating by membership
	// against the original maps under the held locks. The frozen 4096 bound
	// applies to the merged union (nativeDefaultUnion.bounded), not to the
	// physical sum of original+fork copies.
	union := legacyUnionShape(original, fork)
	var unionCount uint64
	for _, n := range union {
		unionCount += n
	}
	if unionCount > 4096 || union[6] != 0 {
		return nil, ErrLegacySourceRestricted
	}
	p := &NativeDefaultLegacyCopyPlan{binding: b, stamp: originalStamp, forkVer: forkVer, forkEpoch: forkEpoch, forkFlags: forkFlags, shape: total, count: count, bytes: bytes, unionShape: union, unionCount: unionCount}
	p.self = p
	return p, nil
}

// legacyUnionShape returns the per-map sizes of the merged union without
// allocating, under original -> fork locks. Each fork entry missing from the
// corresponding original map adds one; fork entries already present (including
// equal-key/equal-value duplicates) are one logical record.
func legacyUnionShape(original, fork nativeDefaultLegacyData) [7]uint64 {
	out := [7]uint64{uint64(len(original.bindings)), uint64(len(original.kb)), uint64(len(original.metadata)), uint64(len(original.documents)), uint64(len(original.handoffs)), uint64(len(original.assets)), uint64(len(original.wiki))}
	for k := range fork.bindings {
		if _, ok := original.bindings[k]; !ok {
			out[0]++
		}
	}
	for k := range fork.kb {
		if _, ok := original.kb[k]; !ok {
			out[1]++
		}
	}
	for k := range fork.metadata {
		if _, ok := original.metadata[k]; !ok {
			out[2]++
		}
	}
	for k := range fork.documents {
		if _, ok := original.documents[k]; !ok {
			out[3]++
		}
	}
	for k := range fork.handoffs {
		if _, ok := original.handoffs[k]; !ok {
			out[4]++
		}
	}
	for k := range fork.assets {
		if _, ok := original.assets[k]; !ok {
			out[5]++
		}
	}
	for k := range fork.wiki {
		if _, ok := original.wiki[k]; !ok {
			out[6]++
		}
	}
	return out
}

// MeasureD1CopyPlan performs a fully non-allocating scalar measurement under
// the original and fork owners' locks (original -> fork) and returns a sealed
// scalar plan bound to the exact original stamp, fork version/epoch/flags and
// map shape. It allocates no descriptor slice or map; BindD1CopyDescriptor
// builds the canonical identity descriptor only after the caller has reserved
// D1CopyPlanWorkingBytes.
func (b *NativeDefaultLegacyObservationBinding) MeasureD1CopyPlan() (plan *NativeDefaultLegacyCopyPlan, err error) {
	if b == nil || b.original == nil || b.fork == nil {
		return nil, ErrNativeWikiNamespaceD1
	}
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
	if len(b.fork.wikiMetadata) != 0 || b.fork.nativeReservation != b && b.fork.nativeReservation != nil {
		return nil, ErrNativeWikiNamespaceD1
	}
	if b.fork.assetConflict || b.fork.excluded {
		return nil, ErrLegacySourceRestricted
	}
	return measureD1CopyPlanLocked(b, originalStamp, b.fork.nativeVersion, b.fork.nativeEpoch, legacyForkFlags(b.fork.assetConflict, b.fork.excluded), original, fork)
}

// canonicalD1CopyIdentitiesLocked builds the canonical bounded identity set
// descriptor from the borrowed owner maps while the caller holds the
// original -> fork lock pair. Typed mapping matches the ledger
// CheckNativeWikiNamespaceD1Affected convention: KB/metadata keys kind 1,
// document/asset/handoff record IDs kind 2, handoff source IDs kind 5.
// Original/fork duplicates collapse via the dedupe set before the 4096 unique
// ceiling is checked. Both the slice and map are allocated at the fixed
// 4096 ceiling so append never grows beyond the precharged recipe.
func canonicalD1CopyIdentitiesLocked(original, fork nativeDefaultLegacyData) ([]NativeWikiNamespaceD1Identity, error) {
	identities := make([]NativeWikiNamespaceD1Identity, 0, D1CopyPlanMaxIdentities)
	seen := make(map[NativeWikiNamespaceD1Identity]struct{}, D1CopyPlanMaxIdentities)
	addID := func(kind uint8, id string) bool {
		if id == "" || len(id) > 256 {
			return false
		}
		key := NativeWikiNamespaceD1Identity{Kind: kind, ID: id}
		if _, exists := seen[key]; exists {
			return true
		}
		if len(seen) >= D1CopyPlanMaxIdentities {
			return false
		}
		seen[key] = struct{}{}
		identities = append(identities, key)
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
				if !addID(5, v.Source) {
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
	return identities, nil
}

// validateD1CopyPlanLocked is the single private state validation used by
// VerifyD1CopyPlan, ConsumeD1CopyPlan, CloneUnderPlan and
// BindD1CopyDescriptor. The caller MUST hold the original -> fork lock pair.
// It checks consumed state, binding/self identity, original stamp, fork
// version/epoch/flags, shape, count, bytes and (when descriptorBound) the
// canonical identity descriptor against a rebuild from the locked maps.
// claim=true atomically marks the plan consumed inside the same lock window.
func (b *NativeDefaultLegacyObservationBinding) validateD1CopyPlanLocked(p *NativeDefaultLegacyCopyPlan, requireDescriptor, claim bool) error {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b || p.consumed {
		return ErrNativeWikiNamespaceD1
	}
	if err := b.checkLocked(); err != nil {
		return err
	}
	if b.original.assetConflict || b.original.excluded {
		return ErrLegacySourceRestricted
	}
	if b.original.nativeDefaultStampLocked() != p.stamp {
		return ErrNativeWikiNamespaceD1
	}
	if b.fork.nativeVersion != p.forkVer || b.fork.nativeEpoch != p.forkEpoch || legacyForkFlags(b.fork.assetConflict, b.fork.excluded) != p.forkFlags || len(b.fork.wikiMetadata) != 0 {
		return ErrLegacySourceRestricted
	}
	if b.fork.assetConflict || b.fork.excluded {
		return ErrLegacySourceRestricted
	}
	if requireDescriptor && !p.descriptorBound {
		return ErrNativeWikiNamespaceD1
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
	union := legacyUnionShape(original, fork)
	var unionCount uint64
	for _, n := range union {
		unionCount += n
	}
	if unionCount != p.unionCount || union != p.unionShape || unionCount > 4096 || union[6] != 0 {
		return ErrNativeWikiNamespaceD1
	}
	if requireDescriptor {
		rebuilt, err := canonicalD1CopyIdentitiesLocked(original, fork)
		if err != nil {
			return err
		}
		if len(rebuilt) != len(p.identities) {
			return ErrNativeWikiNamespaceD1
		}
		for i := range rebuilt {
			if rebuilt[i] != p.identities[i] {
				return ErrNativeWikiNamespaceD1
			}
		}
	}
	if claim {
		p.consumed = true
	}
	return nil
}

// BindD1CopyDescriptor allocates the sealed canonical identity descriptor
// only after the caller reserved D1CopyPlanWorkingBytes. It validates the
// scalar plan under the original -> fork lock pair before allocating and
// stores the canonical deduplicated identity set at the fixed 4096 ceiling.
// It never claims/consumes the plan.
func (b *NativeDefaultLegacyObservationBinding) BindD1CopyDescriptor(p *NativeDefaultLegacyCopyPlan) error {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b {
		return ErrNativeWikiNamespaceD1
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	if err := b.validateD1CopyPlanLocked(p, false, false); err != nil {
		return err
	}
	if p.descriptorBound {
		return ErrNativeWikiNamespaceD1
	}
	original := nativeDefaultLegacyData{bindings: b.originalData.bindings, kb: b.originalData.kb, metadata: b.originalData.metadata, documents: b.originalData.documents, handoffs: b.originalData.handoffs, assets: b.originalData.assets, wiki: b.originalData.wiki}
	fork := nativeDefaultLegacyData{bindings: b.fork.nativeBindings, kb: b.fork.kb, metadata: b.fork.metadata, documents: b.fork.documents, handoffs: b.fork.handoffs, assets: b.fork.assetVersions, wiki: b.fork.wikiMetadata}
	identities, err := canonicalD1CopyIdentitiesLocked(original, fork)
	if err != nil {
		return err
	}
	p.identities, p.descriptorBound = identities, true
	return nil
}

// VerifyD1CopyPlan re-measures fully (scalar + canonical identity descriptor)
// under the original -> fork lock pair through the common private validation
// routine and requires the complete bound package to equal the plan exactly.
// It requires a bound descriptor and never claims/consumes the plan.
func (b *NativeDefaultLegacyObservationBinding) VerifyD1CopyPlan(p *NativeDefaultLegacyCopyPlan) error {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b {
		return ErrNativeWikiNamespaceD1
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	return b.validateD1CopyPlanLocked(p, true, false)
}

// ConsumeD1CopyPlan validates the complete plan state (scalar + canonical
// identity descriptor) under the original -> fork lock pair and atomically
// claims it once through the same private routine as CloneUnderPlan.
func (b *NativeDefaultLegacyObservationBinding) ConsumeD1CopyPlan(p *NativeDefaultLegacyCopyPlan) error {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b {
		return ErrNativeWikiNamespaceD1
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	return b.validateD1CopyPlanLocked(p, true, true)
}

func (p *NativeDefaultLegacyCopyPlan) Count() uint64 {
	if p == nil {
		return 0
	}
	return p.count
}

// AffectedIdentityCount returns the sealed canonical identity count (scalar).
func (p *NativeDefaultLegacyCopyPlan) AffectedIdentityCount() int {
	if p == nil || !p.descriptorBound {
		return 0
	}
	return len(p.identities)
}

// AffectedIdentityAt returns scalar fields of one sealed canonical identity
// without allocating or copying the slice.
func (p *NativeDefaultLegacyCopyPlan) AffectedIdentityAt(i int) (kind uint8, id string, tenant uint64, ok bool) {
	if p == nil || !p.descriptorBound || i < 0 || i >= len(p.identities) {
		return 0, "", 0, false
	}
	v := p.identities[i]
	return v.Kind, v.ID, v.Tenant, true
}

// UnionCount returns the logical merged union record count (<=4096).
func (p *NativeDefaultLegacyCopyPlan) UnionCount() uint64 {
	if p == nil {
		return 0
	}
	return p.unionCount
}

func (p *NativeDefaultLegacyCopyPlan) ShapeForTest() [7]uint64 {
	if p == nil {
		return [7]uint64{}
	}
	return p.shape
}

func (p *NativeDefaultLegacyCopyPlan) ConsumedForTest() bool { return p != nil && p.consumed }

func (p *NativeDefaultLegacyCopyPlan) DescriptorBoundForTest() bool {
	return p != nil && p.descriptorBound
}

func (p *NativeDefaultLegacyCopyPlan) Bytes() uint64 {
	if p == nil {
		return 0
	}
	return p.bytes
}

// CloneUnderPlan validates (scalar + canonical identity descriptor) and claims
// the sealed plan atomically under the original -> fork lock pair through the
// common private routine, then clones the exact original+fork union while the
// same locks remain held. Concurrent consumers serialize on the locks and
// exactly one consumes the plan. Consumption occurs before the union
// allocation; a failed union returns an error with the plan already consumed
// (fail-closed, never retriable) and locks released by defer.
func (b *NativeDefaultLegacyObservationBinding) CloneUnderPlan(p *NativeDefaultLegacyCopyPlan) (nativeDefaultLegacyData, error) {
	if b == nil || b.original == nil || b.fork == nil || p == nil || p.self != p || p.binding != b {
		return nativeDefaultLegacyData{}, ErrNativeWikiNamespaceD1
	}
	b.original.mu.Lock()
	defer b.original.mu.Unlock()
	b.fork.mu.Lock()
	defer b.fork.mu.Unlock()
	if err := b.validateD1CopyPlanLocked(p, true, true); err != nil {
		return nativeDefaultLegacyData{}, err
	}
	fork := nativeDefaultLegacyData{bindings: b.fork.nativeBindings, kb: b.fork.kb, metadata: b.fork.metadata, documents: b.fork.documents, handoffs: b.fork.handoffs, assets: b.fork.assetVersions, wiki: b.fork.wikiMetadata}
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
