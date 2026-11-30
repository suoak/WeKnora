package main
import("context";"errors";"reflect";"sync")
func (t *PortalKBTarget) RevalidateOriginal(ctx context.Context) error {
	if t == nil || t.resolver == nil || !t.resolver.Enabled {
		return ErrForbidden
	}
	p, ok := ctx.Value(PrincipalContextKey).(Principal)
	if !ok || p != t.principal || !reflect.DeepEqual(CallerFromContext(ctx), t.caller) ||
		!reflect.DeepEqual(normalizedReadCredential(ctx), t.credential) {
		return ErrUnauthorized
	}
	employee, err := t.resolver.Employees.IsEnterpriseEmployee(ctx, p.ID)
	if err != nil {
		return err
	}
	if !employee {
		return ErrForbidden
	}
	if t.public != nil {
		if err := t.resolver.Public.RevalidateOriginal(ctx, t.public); err != nil {
			return err
		}
		// Whole-KB public admission already verifies every document policy and
		// current version. Reuse the live KB/Key base once per operation, rather
		// than loading N whole-KB snapshots for N individual documents.
		for _, operation := range []DocumentOperation{DocumentRead, DocumentSearch} {
			if err := t.resolver.Documents.base.CheckDocumentReadBase(ctx, t.descriptor.TenantID, t.descriptor.ID, operation, true); err != nil {
				return err
			}
		}
		return nil
	}
	if t.privateSnapshot != nil {
		fresh, e := loadPortalDocumentSnapshot(
			ctx, t.resolver.Store, t.resolver.PublishedDefaults, p.ID, t.credential.KeyID, t.descriptor.ID,
		)
		if e != nil {
			return e
		}
		if !samePortalSnapshot(fresh, t.privateSnapshot) {
			return ErrForbidden
		}
		if e := checkLiveDocumentCredential(fresh, p.ID, t.credential.KeyID, true); e != nil {
			return e
		}
		private, e := t.privateContext(ctx)
		if e != nil {
			return e
		}
		for _, operation := range []DocumentOperation{DocumentRead, DocumentSearch} {
			if e := t.resolver.Documents.base.CheckDocumentReadBase(private, t.descriptor.TenantID, t.descriptor.ID, operation, false); e != nil {
				return e
			}
		}
		return nil
	}
	if len(t.reads) == 0 || len(t.searches) != len(t.reads) {
		return ErrForbidden
	}
	private, err := t.privateContext(ctx)
	if err != nil {
		return err
	}
	for _, g := range append(append([]*DocumentReadGrant{}, t.reads...), t.searches...) {
		if err := g.Revalidate(private); err != nil {
			return err
		}
	}
	return nil
}
func (r *EnterprisePublicReader) RevalidateOriginal(ctx context.Context, grant *EnterpriseReadGrant) error {
	if grant == nil {
		return ErrForbidden
	}
	fresh, err := r.Authorize(ctx, grant.kbID)
	if err != nil {
		return err
	}
	if fresh.userID != grant.userID || fresh.keyID != grant.keyID ||
		!samePortalSnapshot(fresh.snapshot, grant.snapshot) {
		return ErrForbidden
	}
	return nil
}
func (t *PortalKBTarget) Revalidate(ctx context.Context) error {
	phase3FinalRecordFailure(ctx, phase3TARGET_ENTER, nil)
	if t == nil || t.resolver == nil || !t.resolver.Enabled {
		phase3FinalRecordFailure(ctx, phase3TARGET_UNAVAILABLE, ErrForbidden)
		return ErrForbidden
	}
	p, ok := ctx.Value(PrincipalContextKey).(Principal)
	if !ok || p != t.principal || !reflect.DeepEqual(CallerFromContext(ctx), t.caller) ||
		!reflect.DeepEqual(normalizedReadCredential(ctx), t.credential) {
		phase3FinalRecordFailure(ctx, phase3TARGET_CONTEXT_DENIED, ErrUnauthorized)
		return ErrUnauthorized
	}
	employee, err := t.resolver.Employees.IsEnterpriseEmployee(ctx, p.ID)
	if err != nil {
		phase3FinalRecordFailure(ctx, phase3TARGET_EMPLOYEE_ERROR, err)
		return err
	}
	if !employee {
		phase3FinalRecordFailure(ctx, phase3TARGET_EMPLOYEE_DENIED, ErrForbidden)
		return ErrForbidden
	}
	if t.public != nil {
		if err := t.resolver.Public.Revalidate(ctx, t.public); err != nil {
			phase3FinalRecordFailure(ctx, phase3TARGET_PUBLIC_RETURN_ERROR, err)
			return err
		}
		// Whole-KB public admission already verifies every document policy and
		// current version. Reuse the live KB/Key base once per operation, rather
		// than loading N whole-KB snapshots for N individual documents.
		for _, operation := range []DocumentOperation{DocumentRead, DocumentSearch} {
			if err := t.resolver.Documents.base.CheckDocumentReadBase(ctx, t.descriptor.TenantID, t.descriptor.ID, operation, true); err != nil {
				phase3FinalBaseFailure(ctx, true, operation, err)
				return err
			}
		}
		return nil
	}
	if t.privateSnapshot != nil {
		fresh, e := loadPortalDocumentSnapshot(
			ctx, t.resolver.Store, t.resolver.PublishedDefaults, p.ID, t.credential.KeyID, t.descriptor.ID,
		)
		if e != nil {
			phase3FinalRecordFailure(ctx, phase3TARGET_PRIVATE_LOAD_ERROR, e)
			return e
		}
		if !samePortalSnapshot(fresh, t.privateSnapshot) {
			phase3FinalRecordFailure(ctx, phase3TARGET_PRIVATE_SNAPSHOT_DIFFERENCE, ErrForbidden)
			phase3FinalSnapshotDiff(ctx, fresh, t.privateSnapshot)
			return ErrForbidden
		}
		if e := checkLiveDocumentCredential(fresh, p.ID, t.credential.KeyID, true); e != nil {
			phase3FinalRecordFailure(ctx, phase3TARGET_PRIVATE_CREDENTIAL_ERROR, e)
			return e
		}
		private, e := t.privateContext(ctx)
		if e != nil {
			phase3FinalRecordFailure(ctx, phase3TARGET_PRIVATE_CONTEXT_ERROR, e)
			return e
		}
		for _, operation := range []DocumentOperation{DocumentRead, DocumentSearch} {
			if e := t.resolver.Documents.base.CheckDocumentReadBase(private, t.descriptor.TenantID, t.descriptor.ID, operation, false); e != nil {
				phase3FinalBaseFailure(ctx, false, operation, e)
				return e
			}
		}
		return nil
	}
	if len(t.reads) == 0 || len(t.searches) != len(t.reads) {
		phase3FinalRecordFailure(ctx, phase3TARGET_GRANT_SET_INVALID, ErrForbidden)
		return ErrForbidden
	}
	private, err := t.privateContext(ctx)
	if err != nil {
		phase3FinalRecordFailure(ctx, phase3TARGET_DOCUMENT_CONTEXT_ERROR, err)
		return err
	}
	for _, g := range append(append([]*DocumentReadGrant{}, t.reads...), t.searches...) {
		if err := g.Revalidate(private); err != nil {
			phase3FinalRecordFailure(ctx, phase3TARGET_DOCUMENT_GRANT_ERROR, err)
			return err
		}
	}
	return nil
}
func (r *EnterprisePublicReader) Revalidate(ctx context.Context, grant *EnterpriseReadGrant) error {
	phase3FinalRecordFailure(ctx, phase3PUBLIC_ENTER, nil)
	if grant == nil {
		phase3FinalRecordFailure(ctx, phase3PUBLIC_GRANT_NIL, ErrForbidden)
		return ErrForbidden
	}
	fresh, err := r.Authorize(ctx, grant.kbID)
	if err != nil {
		phase3FinalRecordFailure(ctx, phase3PUBLIC_FRESH_AUTHORIZE_ERROR, err)
		return err
	}
	if fresh.userID != grant.userID || fresh.keyID != grant.keyID ||
		!samePortalSnapshot(fresh.snapshot, grant.snapshot) {
		if fresh.userID != grant.userID || fresh.keyID != grant.keyID {
			phase3FinalRecordFailure(ctx, phase3PUBLIC_GRANT_IDENTITY_DIFFERENCE, ErrForbidden)
		} else {
			phase3FinalRecordFailure(ctx, phase3PUBLIC_SNAPSHOT_DIFFERENCE, ErrForbidden)
			phase3FinalSnapshotDiff(ctx, fresh.snapshot, grant.snapshot)
		}
		return ErrForbidden
	}
	return nil
}
func samePortalSnapshot(a, b *EnterpriseReadSnapshot) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.CandidateEpoch, y.CandidateEpoch = "", ""
	return reflect.DeepEqual(x, y)
}
func clonePortalSnapshotPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
func clonePortalSnapshotPolicy(value EnterprisePolicy) EnterprisePolicy {
	value.ReviewedBy = clonePortalSnapshotPointer(value.ReviewedBy)
	value.ReviewedAt = clonePortalSnapshotPointer(value.ReviewedAt)
	return value
}
func clonePortalSnapshot(value *EnterpriseReadSnapshot) *EnterpriseReadSnapshot {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Credential.OwnerUserID = clonePortalSnapshotPointer(value.Credential.OwnerUserID)
	cloned.Credential.RevokedAt = clonePortalSnapshotPointer(value.Credential.RevokedAt)
	cloned.Credential.ExpiresAt = clonePortalSnapshotPointer(value.Credential.ExpiresAt)
	cloned.Credential.Capabilities = append(value.Credential.Capabilities[:0:0], value.Credential.Capabilities...)
	cloned.Space = clonePortalSnapshotPolicy(value.Space)
	cloned.KB = clonePortalSnapshotPolicy(value.KB)
	cloned.Documents = append(value.Documents[:0:0], value.Documents...)
	for i := range cloned.Documents {
		cloned.Documents[i].EnterprisePolicy = clonePortalSnapshotPolicy(value.Documents[i].EnterprisePolicy)
	}
	return &cloned
}

// Phase3 final-auth diagnostics exist only in this private Go build overlay.
type phase3FinalDiagContextKey struct{}
type phase3FinalDiagKey struct { stage, cause int }
type Phase3FinalAuthDiagnostics struct { mu sync.Mutex; counts map[phase3FinalDiagKey]uint64 }
const (
	phase3TARGET_ENTER = iota
	phase3PUBLIC_ENTER
	phase3TARGET_UNAVAILABLE
	phase3TARGET_CONTEXT_DENIED
	phase3TARGET_EMPLOYEE_ERROR
	phase3TARGET_EMPLOYEE_DENIED
	phase3TARGET_PUBLIC_RETURN_ERROR
	phase3TARGET_PUBLIC_BASE_READ_ERROR
	phase3TARGET_PUBLIC_BASE_SEARCH_ERROR
	phase3TARGET_PRIVATE_LOAD_ERROR
	phase3TARGET_PRIVATE_SNAPSHOT_DIFFERENCE
	phase3TARGET_PRIVATE_CREDENTIAL_ERROR
	phase3TARGET_PRIVATE_CONTEXT_ERROR
	phase3TARGET_PRIVATE_BASE_READ_ERROR
	phase3TARGET_PRIVATE_BASE_SEARCH_ERROR
	phase3TARGET_GRANT_SET_INVALID
	phase3TARGET_DOCUMENT_CONTEXT_ERROR
	phase3TARGET_DOCUMENT_GRANT_ERROR
	phase3PUBLIC_GRANT_NIL
	phase3PUBLIC_FRESH_AUTHORIZE_ERROR
	phase3PUBLIC_GRANT_IDENTITY_DIFFERENCE
	phase3PUBLIC_SNAPSHOT_DIFFERENCE
	phase3DIFF_SNAPSHOT_NIL
	phase3DIFF_SUBJECT
	phase3DIFF_CREDENTIAL
	phase3DIFF_TENANT_PORTAL
	phase3DIFF_KB_ANCHOR
	phase3DIFF_SPACE_POLICY_AUTHORITY
	phase3DIFF_SPACE_POLICY_ANNOTATION
	phase3DIFF_KB_POLICY_AUTHORITY
	phase3DIFF_KB_POLICY_ANNOTATION
	phase3DIFF_DOCUMENT_IDENTITIES
	phase3DIFF_DOCUMENT_READ_STATE
	phase3DIFF_DOCUMENT_CURRENT_VERSION
	phase3DIFF_DOCUMENT_POLICY_AUTHORITY
	phase3DIFF_DOCUMENT_POLICY_ANNOTATION
)
const (
	phase3ErrNONE = iota
	phase3ErrFORBIDDEN
	phase3ErrUNAUTHORIZED
	phase3ErrOWNERSHIP_FORBIDDEN
	phase3ErrNOT_FOUND
	phase3ErrLEGACY_SOURCE_RESTRICTED
	phase3ErrCONTEXT_DEADLINE
	phase3ErrCONTEXT_CANCELED
	phase3ErrDATABASE_SQLSTATE
	phase3ErrOPAQUE_UNTYPED
)
var phase3FinalStageNames = [...]string{"TARGET_ENTER","PUBLIC_ENTER","TARGET_UNAVAILABLE","TARGET_CONTEXT_DENIED","TARGET_EMPLOYEE_ERROR","TARGET_EMPLOYEE_DENIED","TARGET_PUBLIC_RETURN_ERROR","TARGET_PUBLIC_BASE_READ_ERROR","TARGET_PUBLIC_BASE_SEARCH_ERROR","TARGET_PRIVATE_LOAD_ERROR","TARGET_PRIVATE_SNAPSHOT_DIFFERENCE","TARGET_PRIVATE_CREDENTIAL_ERROR","TARGET_PRIVATE_CONTEXT_ERROR","TARGET_PRIVATE_BASE_READ_ERROR","TARGET_PRIVATE_BASE_SEARCH_ERROR","TARGET_GRANT_SET_INVALID","TARGET_DOCUMENT_CONTEXT_ERROR","TARGET_DOCUMENT_GRANT_ERROR","PUBLIC_GRANT_NIL","PUBLIC_FRESH_AUTHORIZE_ERROR","PUBLIC_GRANT_IDENTITY_DIFFERENCE","PUBLIC_SNAPSHOT_DIFFERENCE","DIFF_SNAPSHOT_NIL","DIFF_SUBJECT","DIFF_CREDENTIAL","DIFF_TENANT_PORTAL","DIFF_KB_ANCHOR","DIFF_SPACE_POLICY_AUTHORITY","DIFF_SPACE_POLICY_ANNOTATION","DIFF_KB_POLICY_AUTHORITY","DIFF_KB_POLICY_ANNOTATION","DIFF_DOCUMENT_IDENTITIES","DIFF_DOCUMENT_READ_STATE","DIFF_DOCUMENT_CURRENT_VERSION","DIFF_DOCUMENT_POLICY_AUTHORITY","DIFF_DOCUMENT_POLICY_ANNOTATION"}
var phase3FinalCauseNames = [...]string{"NONE","FORBIDDEN","UNAUTHORIZED","OWNERSHIP_FORBIDDEN","NOT_FOUND","LEGACY_SOURCE_RESTRICTED","CONTEXT_DEADLINE","CONTEXT_CANCELED","DATABASE_SQLSTATE","OPAQUE_UNTYPED"}
func WithPhase3FinalAuthDiagnostics(ctx context.Context) (context.Context, *Phase3FinalAuthDiagnostics) {
 sink := &Phase3FinalAuthDiagnostics{counts: make(map[phase3FinalDiagKey]uint64)}
 return context.WithValue(ctx, phase3FinalDiagContextKey{}, sink), sink
}
func (sink *Phase3FinalAuthDiagnostics) Snapshot() map[string]uint64 {
 out := map[string]uint64{}
 if sink == nil { return out }
 sink.mu.Lock(); defer sink.mu.Unlock()
 for key, count := range sink.counts {
  if key.stage >= 0 && key.stage < len(phase3FinalStageNames) && key.cause >= 0 && key.cause < len(phase3FinalCauseNames) {
   out[phase3FinalStageNames[key.stage]+"."+phase3FinalCauseNames[key.cause]] = count
  }
 }
 return out
}
func phase3FinalRecord(ctx context.Context, stage, cause int) {
 defer func(){ _ = recover() }() // Observation must never change original outcome.
 if ctx == nil { return }
 sink, _ := ctx.Value(phase3FinalDiagContextKey{}).(*Phase3FinalAuthDiagnostics)
 if sink == nil || stage < 0 || stage >= len(phase3FinalStageNames) || cause < 0 || cause >= len(phase3FinalCauseNames) { return }
 sink.mu.Lock(); defer sink.mu.Unlock()
 sink.counts[phase3FinalDiagKey{stage,cause}]++
}
func phase3FinalErrorClass(err error) int {
 switch {
 case err == nil: return phase3ErrNONE
 case errors.Is(err, ErrForbidden): return phase3ErrFORBIDDEN
 case errors.Is(err, ErrUnauthorized): return phase3ErrUNAUTHORIZED
 case errors.Is(err, ErrOwnershipForbidden): return phase3ErrOWNERSHIP_FORBIDDEN
 case errors.Is(err, ErrNotFound): return phase3ErrNOT_FOUND
 case errors.Is(err, ErrLegacySourceRestricted): return phase3ErrLEGACY_SOURCE_RESTRICTED
 case errors.Is(err, context.DeadlineExceeded): return phase3ErrCONTEXT_DEADLINE
 case errors.Is(err, context.Canceled): return phase3ErrCONTEXT_CANCELED
 }
 var state interface { SQLState() string }
 if errors.As(err, &state) {
  code := state.SQLState()
  valid := len(code) == 5
  for _, c := range code { valid = valid && (c >= '0' && c <= '9' || c >= 'A' && c <= 'Z') }
  if valid { return phase3ErrDATABASE_SQLSTATE }
 }
 return phase3ErrOPAQUE_UNTYPED
}
func phase3FinalRecordFailure(ctx context.Context, stage int, err error) {
 defer func(){ _ = recover() }()
 phase3FinalRecord(ctx, stage, phase3FinalErrorClass(err))
}
func phase3FinalBaseFailure(ctx context.Context, public bool, operation DocumentOperation, err error) {
 stage := phase3TARGET_PRIVATE_BASE_SEARCH_ERROR
 if public { stage = phase3TARGET_PUBLIC_BASE_SEARCH_ERROR }
 if operation == DocumentRead {
  stage = phase3TARGET_PRIVATE_BASE_READ_ERROR
  if public { stage = phase3TARGET_PUBLIC_BASE_READ_ERROR }
 }
 phase3FinalRecordFailure(ctx, stage, err)
}
func phase3FinalPolicyDiff(a,b EnterprisePolicy) (authority, annotation bool) {
 annotation = a.UpdatedBy != b.UpdatedBy || a.Reason != b.Reason || !reflect.DeepEqual(a.UpdatedAt,b.UpdatedAt)
 // Zero annotation fields only on these local copies for diagnostic grouping.
 // The authoritative samePortalSnapshot comparison remains entirely unchanged.
 a.UpdatedBy,b.UpdatedBy,a.Reason,b.Reason = "","","",""
 a.UpdatedAt,b.UpdatedAt = EnterprisePolicy{}.UpdatedAt,EnterprisePolicy{}.UpdatedAt
 return !reflect.DeepEqual(a,b), annotation
}
func phase3FinalSnapshotDiff(ctx context.Context, a,b *EnterpriseReadSnapshot) {
 defer func(){ _ = recover() }()
 note := func(stage int){ phase3FinalRecord(ctx,stage,phase3ErrNONE) }
 if a == nil || b == nil { note(phase3DIFF_SNAPSHOT_NIL); return }
 if a.UserID != b.UserID || a.UserActive != b.UserActive { note(phase3DIFF_SUBJECT) }
 if !reflect.DeepEqual(a.Credential,b.Credential) { note(phase3DIFF_CREDENTIAL) }
 if a.TenantID != b.TenantID || a.TenantActive != b.TenantActive || a.PortalPublished != b.PortalPublished { note(phase3DIFF_TENANT_PORTAL) }
 if a.KBID != b.KBID || a.KBType != b.KBType || a.KBTemporary != b.KBTemporary || a.PortalPublicBlocked != b.PortalPublicBlocked { note(phase3DIFF_KB_ANCHOR) }
 if auth,annotation := phase3FinalPolicyDiff(a.Space,b.Space); auth || annotation {
  if auth { note(phase3DIFF_SPACE_POLICY_AUTHORITY) }; if annotation { note(phase3DIFF_SPACE_POLICY_ANNOTATION) }
 }
 if auth,annotation := phase3FinalPolicyDiff(a.KB,b.KB); auth || annotation {
  if auth { note(phase3DIFF_KB_POLICY_AUTHORITY) }; if annotation { note(phase3DIFF_KB_POLICY_ANNOTATION) }
 }
 if len(a.Documents) != len(b.Documents) { note(phase3DIFF_DOCUMENT_IDENTITIES) }
 for i := 0; i < len(a.Documents) && i < len(b.Documents); i++ {
  x,y := a.Documents[i],b.Documents[i]
  if x.ID != y.ID || x.TenantID != y.TenantID || x.KnowledgeBaseID != y.KnowledgeBaseID { note(phase3DIFF_DOCUMENT_IDENTITIES) }
  if x.Type != y.Type || x.ParseStatus != y.ParseStatus || x.EnableStatus != y.EnableStatus || x.Channel != y.Channel { note(phase3DIFF_DOCUMENT_READ_STATE) }
  if x.CurrentVersion != y.CurrentVersion { note(phase3DIFF_DOCUMENT_CURRENT_VERSION) }
  if auth,annotation := phase3FinalPolicyDiff(x.EnterprisePolicy,y.EnterprisePolicy); auth || annotation {
   if auth { note(phase3DIFF_DOCUMENT_POLICY_AUTHORITY) }; if annotation { note(phase3DIFF_DOCUMENT_POLICY_ANNOTATION) }
  }
 }
}
