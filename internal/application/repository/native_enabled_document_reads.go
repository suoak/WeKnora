package repository

import (
	"context"
	"errors"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type nativeEnabledMaterial struct {
	tx     *gorm.DB
	kind   types.NativeEnabledStep
	header types.NativeEnabledHeader
	empty  bool
}

// Every expression in this vocabulary is repository-owned and literal.
// The query relation is supplied only by the fixed native bodies below.
func nativeEnabledProjection(kind types.NativeEnabledStep) (projection string, columns []string, first bool) {
	policy := "state,policy,content_class,source_acl_state,inherit_new_ordinary,revision,proposed_by,reviewed_by,reviewed_at,updated_by,updated_at,reason,resource_version"
	switch kind {
	case types.NativeEnabledUserActive:
		projection, first = "is_active", true
	case types.NativeEnabledCredential:
		projection, first = "id,owner_user_id,scope_type,capabilities,revoked_at,expires_at,full_access", true
	case types.NativeEnabledSnapshotAnchor:
		projection, first = "kb.tenant_id,kb.type,kb.is_temporary,pc.status", true
	case types.NativeEnabledSpacePolicy, types.NativeEnabledKBPolicy:
		projection, first = policy, true
	case types.NativeEnabledSpaceVersion:
		projection, columns, first = "id AS tenant_id,updated_at", []string{"id", "updated_at"}, true
	case types.NativeEnabledKBVersion:
		projection, columns, first = "tenant_id,id AS kb_id,updated_at", []string{"tenant_id", "id", "updated_at"}, true
	case types.NativeEnabledKBVersionChildren:
		projection = "id,tenant_id"
	case types.NativeEnabledSnapshotDocuments:
		projection = "id,tenant_id,knowledge_base_id,type,parse_status,enable_status,channel"
	case types.NativeEnabledSnapshotPolicies:
		projection = "knowledge_id," + policy
	case types.NativeEnabledSnapshotDocumentRows:
		projection, columns = "id,tenant_id,knowledge_base_id AS kb_id,updated_at", []string{"id", "tenant_id", "knowledge_base_id", "updated_at"}
	case types.NativeEnabledSnapshotEpochs:
		projection = "knowledge_id,generation,incarnation"
	case types.NativeEnabledCanonicalChunks:
		projection = "knowledge_id,id,content_revision,updated_at,is_enabled,deleted_at"
	case types.NativeEnabledSubjectGrant:
		projection, first = "knowledge_id,user_id,operation,state,revision,resource_version", true
	case types.NativeEnabledKeyMode:
		projection, first = "personal_scope_mode", true
	case types.NativeEnabledKeyParent:
		projection, first = "id,api_key_id,tenant_id,kb_scope_mode", true
	case types.NativeEnabledKeyChildren:
		projection = "id,api_key_tenant_scope_id,api_key_id,tenant_id,knowledge_base_id,source_type,kb_share_id"
	}
	if columns == nil && projection != "" {
		columns = strings.Split(projection, ",")
	}
	return
}

func nativeEnabledStepSize(columns []string) (string, string) {
	sizes, bad := make([]string, len(columns)), make([]string, len(columns))
	for i, column := range columns {
		sizes[i] = "CASE typeof(" + column + ") WHEN 'null' THEN 0 WHEN 'integer' THEN 8 WHEN 'real' THEN 8 WHEN 'text' THEN octet_length(" + column + ") WHEN 'blob' THEN octet_length(" + column + ") ELSE 0 END"
		bad[i] = "CASE typeof(" + column + ") WHEN 'null' THEN 0 WHEN 'integer' THEN 0 WHEN 'real' THEN 0 WHEN 'text' THEN 0 WHEN 'blob' THEN 0 ELSE 1 END"
	}
	return strings.Join(sizes, "+"), strings.Join(bad, "+")
}

// Ordinary calls keep their exact query and scanner. Issued enabled calls get
// a numeric header, one Count0 fence and a whole-relation material predicate.
// No arbitrary caller can supply this private helper with a query or SQL.
func prepareNativeEnabledMaterial(q *gorm.DB, kind types.NativeEnabledStep) (*gorm.DB, *nativeEnabledMaterial, error) {
	selected, err := types.BeginNativeEnabledStep(q, kind)
	if err != nil || !selected {
		return q, nil, err
	}
	projection, columns, first := nativeEnabledProjection(kind)
	if projection == "" {
		return nil, nil, access.ErrNativeWikiNamespaceUnsupportedTerminal
	}
	if kind == types.NativeEnabledKeyParent {
		q = q.Model(&types.APIKeyTenantScope{}).Order("api_key_tenant_scopes.id")
	}
	size, bad := nativeEnabledStepSize(columns)
	// These finite, private views remain in the already-issued snapshot
	// Config domain. A caller-created Session is never enrolled by this code.
	view := func(options *gorm.Session) *gorm.DB {
		clone := q.Session(options)
		clone.Config = q.Config
		return clone
	}
	source := view(&gorm.Session{}).Select(size + " AS n," + bad + " AS bad")
	if first {
		source = source.Limit(1)
	}
	material := &nativeEnabledMaterial{tx: q, kind: kind}
	for fence := 0; fence < 2; fence++ {
		rows, cause := view(&gorm.Session{NewDB: true}).Table("(?) AS measured", source).
			Select("COUNT(*),COALESCE(MAX(n),0),COALESCE(SUM(n),0),COALESCE(SUM(bad),0)").Rows()
		if cause == nil {
			if !rows.Next() {
				cause = errors.Join(rows.Err(), access.ErrNativeWikiNamespaceUnsupportedTerminal)
			} else {
				cause = rows.Scan(&material.header.Count, &material.header.MaxRowBytes, &material.header.TotalBytes, &material.header.Invalid)
				if cause == nil && rows.Next() {
					cause = access.ErrNativeWikiNamespaceUnsupportedTerminal
				}
			}
			cause = errors.Join(cause, rows.Close(), rows.Err())
		}
		if err = types.CompleteNativeEnabledStepHeader(q, kind, material.header, cause); err != nil {
			return nil, nil, errors.Join(cause, err)
		}
		if material.header.Count != 0 || fence == 1 {
			break
		}
		if _, err = types.BeginNativeEnabledStep(q, kind); err != nil {
			return nil, nil, err
		}
	}
	if err = types.BeginNativeEnabledStepMaterial(q, kind); err != nil {
		return nil, nil, err
	}
	return view(&gorm.Session{}).Select(projection).Where(d1OuterWholeGate, source, material.header.Count,
		material.header.MaxRowBytes, material.header.TotalBytes, uint64(16<<20)), material, nil
}

func (material *nativeEnabledMaterial) finish(read *gorm.DB) error {
	if material == nil {
		return read.Error
	}
	err := types.CompleteNativeEnabledStepMaterial(material.tx, material.kind, read.RowsAffected, read.Error)
	material.empty = material.header.Count == 0 && (err == nil || err == gorm.ErrRecordNotFound)
	return err
}

func (material *nativeEnabledMaterial) missing(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound) && (material == nil || material.empty)
}

type nativeEnabledDocumentIdentityRead struct {
	original *knowledgeRepository
	frame    *gorm.DB
}

type nativeEnabledPolicyStore struct {
	original *EnterpriseAccessRepository
	frame    *gorm.DB
}

type nativeEnabledKeyRead struct {
	original *tenantAPIKeyRepository
	frame    *gorm.DB
}

type nativeEnabledAccountRead struct {
	original *KnowHubPersonalUserVerifier
	frame    *gorm.DB
}

func NewNativeEnabledAccountRead(original any, frame *gorm.DB) (access.EnterpriseEmployeeVerifier, error) {
	r, ok := original.(*KnowHubPersonalUserVerifier)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.DB); err != nil {
		return nil, err
	}
	return &nativeEnabledAccountRead{r, frame}, nil
}
func (r *nativeEnabledAccountRead) IsEnterpriseEmployee(ctx context.Context, user string) (result bool, err error) {
	view := r.frame.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true}).Session(&gorm.Session{})
	view.Statement.DB = view
	call, err := access.BeginNativeEnabledAccount(r.frame, view, ctx, r, user)
	if err != nil {
		return false, err
	}
	defer finishNativeEnabledRead(call, &result, &err)
	return (&KnowHubPersonalUserVerifier{DB: r.frame}).isEnterpriseEmployee(call.ReadContext(), view, user)
}

func NewNativeEnabledKeyRead(original any, frame *gorm.DB) (access.DocumentKeyScopeLookup, error) {
	r, ok := original.(*tenantAPIKeyRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeEnabledKeyRead{r, frame}, nil
}
func (r *nativeEnabledKeyRead) GetUserMCPTenantScope(ctx context.Context, key, tenant uint64) (result *types.APIKeyTenantScope, err error) {
	view := r.frame.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true}).Session(&gorm.Session{})
	view.Statement.DB = view
	call, err := access.BeginNativeEnabledKeyScope(r.frame, view, ctx, r, key, tenant)
	if err != nil {
		return nil, err
	}
	defer finishNativeEnabledRead(call, &result, &err)
	return readUserMCPTenantScopeIssued(call.ReadContext(), view, key, tenant)
}

type nativeEnabledDocumentRows struct {
	original *knowledgeRepository
	frame    *gorm.DB
}
type nativeEnabledMemberRead struct {
	original *tenantMemberRepository
	frame    *gorm.DB
}
type nativeEnabledKBRead struct {
	original *knowledgeBaseRepository
	frame    *gorm.DB
}

func NewNativeEnabledDocumentRows(original any, frame *gorm.DB) (types.NativeEnabledDocumentRows, error) {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeEnabledDocumentRows{r, frame}, nil
}
func NewNativeEnabledMemberRead(original any, frame *gorm.DB) (access.DocumentMembershipLookup, error) {
	r, ok := original.(*tenantMemberRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeEnabledMemberRead{r, frame}, nil
}
func NewNativeEnabledKBRead(original any, frame *gorm.DB) (access.DocumentKBLookup, error) {
	r, ok := original.(*knowledgeBaseRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeEnabledKBRead{r, frame}, nil
}

func finishNativeEnabledRead[T any](call *access.NativeWikiNamespaceA0Call, result *T, err *error) {
	value := recover()
	if value != nil {
		*err = errors.Join(*err, access.ErrNativeWikiNamespacePanic)
	}
	*err = access.CompleteNativeWikiNamespaceNFacadeRead(call, *err)
	if *err != nil {
		var zero T
		*result = zero
	}
	if value != nil {
		panic(value)
	}
}
func (r *nativeEnabledDocumentRows) GetKnowledgeByIDOnly(ctx context.Context, id string) (result *types.Knowledge, err error) {
	call, err := access.BeginNativeEnabledModel(r.frame, ctx, r, access.NativeWikiNamespaceDocuments, id)
	if err != nil {
		return nil, err
	}
	defer finishNativeEnabledRead(call, &result, &err)
	return (&nativeNDocumentRead{original: r.original, frame: r.frame}).readD1Document(call.ReadContext(), id, nil)
}
func (r *nativeEnabledDocumentRows) GetKnowledgeByID(ctx context.Context, tenant uint64, id string) (result *types.Knowledge, err error) {
	call, err := access.BeginNativeEnabledModel(r.frame, ctx, r, access.NativeWikiNamespaceDocuments, id)
	if err != nil {
		return nil, err
	}
	defer finishNativeEnabledRead(call, &result, &err)
	return (&nativeNDocumentRead{original: r.original, frame: r.frame}).readD1Document(call.ReadContext(), id, &tenant)
}
func (r *nativeEnabledMemberRead) GetMembership(ctx context.Context, user string, tenant uint64) (result *types.TenantMember, err error) {
	call, err := access.BeginNativeEnabledModel(r.frame, ctx, r, access.NativeWikiNamespaceA0Members, user)
	if err != nil {
		return nil, err
	}
	defer finishNativeEnabledRead(call, &result, &err)
	return readD1Member(r.frame, call.ReadContext(), user, tenant)
}
func (r *nativeEnabledKBRead) GetKnowledgeBaseByID(ctx context.Context, id string) (result *types.KnowledgeBase, err error) {
	call, err := access.BeginNativeEnabledModel(r.frame, ctx, r, access.NativeWikiNamespaceKBs, id)
	if err != nil {
		return nil, err
	}
	defer finishNativeEnabledRead(call, &result, &err)
	if err = access.BindNativeEnabledKBFlags(call, r.original.contentClocks, r.original.contentDocuments, r.original.contentEntries); err != nil {
		return nil, err
	}
	return (&nativeNKBRead{original: r.original, frame: r.frame, clocks: r.original.contentClocks, documents: r.original.contentDocuments, entries: r.original.contentEntries}).readD1KB(call.ReadContext(), id)
}

// This facade exposes reads only. It deliberately has no mutation methods or
// arbitrary transaction/query operation with which to satisfy a full store.
func NewNativeEnabledPolicyStore(original any, frame *gorm.DB) (access.DocumentPolicyReadStore, error) {
	r, ok := original.(*EnterpriseAccessRepository)
	if !ok || r == nil || r.versions == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeEnabledPolicyStore{original: r, frame: frame}, nil
}

func (r *nativeEnabledPolicyStore) snapshot(ctx context.Context, user string, key uint64, kb string, published bool) (result *types.EnterpriseReadSnapshot, err error) {
	if r == nil || r.original == nil || r.frame == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	snapshot := r.frame.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true}).Session(&gorm.Session{})
	snapshot.Statement.DB = snapshot
	call, err := access.BeginNativeEnabledSnapshot(r.frame, snapshot, ctx, r, user, key, kb, published)
	if err != nil {
		return nil, err
	}
	defer func() {
		value := recover()
		if value != nil {
			err = errors.Join(err, access.ErrNativeWikiNamespacePanic)
		}
		err = access.CompleteNativeWikiNamespaceNFacadeRead(call, err)
		if err != nil {
			result = nil
		}
		if value != nil {
			panic(value)
		}
	}()
	// Cold canonical computation is intentional: the original shared cache is
	// neither copied nor used to omit a required owned consumer.
	native := &EnterpriseAccessRepository{db: r.frame}
	result, err = native.readSnapshotModeOnOwnedTx(call.ReadContext(), snapshot, user, key, kb, false, published)
	return
}

func (r *nativeEnabledPolicyStore) LoadDocumentReadSnapshot(ctx context.Context, user string, key uint64, kb string) (*types.EnterpriseReadSnapshot, error) {
	return r.snapshot(ctx, user, key, kb, false)
}

func (r *nativeEnabledPolicyStore) LoadPublishedDocumentReadSnapshot(ctx context.Context, user string, key uint64, kb string) (*types.EnterpriseReadSnapshot, error) {
	return r.snapshot(ctx, user, key, kb, true)
}

func (r *nativeEnabledPolicyStore) LoadEnterpriseReadSnapshot(ctx context.Context, user string, key uint64, kb string) (*types.EnterpriseReadSnapshot, error) {
	return r.snapshot(ctx, user, key, kb, false)
}

func (r *nativeEnabledPolicyStore) LoadDocumentSubjectGrant(context.Context, string, string, types.DocumentOperation) (*types.DocumentSubjectGrant, error) {
	return nil, access.ErrNativeEnabledDocumentIncomplete
}

func NewNativeEnabledDocumentIdentityRead(original any, frame *gorm.DB) (types.NativeEnabledDocumentIdentityRead, error) {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeEnabledDocumentIdentityRead{original: r, frame: frame}, nil
}

// Only numeric scalars cross the first consumer. CASE keeps class checks
// ahead of direct-column octet_length; no CAST or model hydration occurs.
const nativeEnabledDocumentIdentityHeader = `SELECT count(*),
coalesce(max(CASE WHEN typeof(tenant_id)='integer' AND tenant_id>0 THEN tenant_id ELSE 0 END),0),
coalesce(max(CASE WHEN typeof(knowledge_base_id)='text' THEN octet_length(knowledge_base_id) ELSE 0 END),0),
coalesce(sum(CASE WHEN typeof(tenant_id)='integer' AND tenant_id>0 AND typeof(knowledge_base_id)='text' THEN 0 ELSE 1 END),0)
FROM knowledges WHERE id=? AND deleted_at IS NULL`

const nativeEnabledDocumentIdentityMaterial = `SELECT tenant_id,knowledge_base_id
FROM knowledges WHERE id=? AND deleted_at IS NULL AND tenant_id=?
AND CASE WHEN typeof(knowledge_base_id)='text' THEN octet_length(knowledge_base_id) ELSE -1 END=?
AND (SELECT count(*) FROM knowledges WHERE id=? AND deleted_at IS NULL)=?`

func (r *nativeEnabledDocumentIdentityRead) ReadNativeEnabledDocumentIdentity(ctx context.Context, id string) (result types.NativeEnabledDocumentIdentity, err error) {
	if r == nil || r.original == nil || r.frame == nil {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	call, err := access.BeginNativeEnabledDocumentIdentity(r.frame, ctx, r, id)
	if err != nil {
		return result, err
	}
	defer func() {
		if value := recover(); value != nil {
			err = errors.Join(err, access.CompleteNativeWikiNamespaceNFacadeRead(call, access.ErrNativeWikiNamespacePanic))
			result = types.NativeEnabledDocumentIdentity{}
			panic(value)
		}
		err = errors.Join(err, access.CompleteNativeWikiNamespaceNFacadeRead(call, err))
		if err != nil {
			result = types.NativeEnabledDocumentIdentity{}
		}
	}()
	read := call.ReadContext()
	var count, tenant, bytes, invalid uint64
	for fence := 0; fence < 2; fence++ {
		rows, queryErr := r.frame.WithContext(read).Raw(nativeEnabledDocumentIdentityHeader, id).Rows()
		if queryErr == nil {
			if !rows.Next() {
				queryErr = errors.Join(rows.Err(), access.ErrNativeWikiNamespaceUnsupportedTerminal)
			} else {
				queryErr = rows.Scan(&count, &tenant, &bytes, &invalid)
				if queryErr == nil && rows.Next() {
					queryErr = access.ErrNativeWikiNamespaceUnsupportedTerminal
				}
			}
			queryErr = errors.Join(queryErr, rows.Close(), rows.Err())
		}
		if err = access.NativeEnabledDocumentIdentityHeaderDone(r.frame, read, count, tenant, bytes, invalid, queryErr); err != nil {
			return result, err
		}
		if count != 0 || fence == 1 {
			break
		}
	}
	rows, queryErr := r.frame.WithContext(read).Raw(nativeEnabledDocumentIdentityMaterial, id, tenant, bytes, id, count).Rows()
	if queryErr == nil {
		if rows.Next() {
			result.Count = 1
			queryErr = rows.Scan(&result.Tenant, &result.KB)
			if queryErr == nil && rows.Next() {
				queryErr = access.ErrNativeWikiNamespaceUnsupportedTerminal
			}
		}
		queryErr = errors.Join(queryErr, rows.Close(), rows.Err())
	}
	err = access.NativeEnabledDocumentIdentityMaterialDone(r.frame, read, result, queryErr)
	return result, err
}

// Exact native dispatch precedes any method call. This is pure affinity
// validation, not a transaction capability or arbitrary factory registration.
func CheckNativeEnabledRepositoryRoot(original any, root *gorm.DB) error {
	var db *gorm.DB
	switch r := original.(type) {
	case *knowledgeRepository:
		if r != nil {
			db = r.db
		}
	case *knowledgeBaseRepository:
		if r != nil {
			db = r.db
		}
	case *tenantAPIKeyRepository:
		if r != nil {
			db = r.db
		}
	case *chunkRepository:
		if r != nil {
			db = r.db
		}
	case *EnterpriseAccessRepository:
		if r != nil && r.versions != nil {
			db = r.db
		}
	case *KnowHubPersonalUserVerifier:
		if r != nil {
			db = r.DB
		}
	default:
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if db == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nativeA0RepositoryRoot(db, root)
}

// Fixed root forwarding only: no root/DB/pool getter leaves the repository.
// Access owns preflight, resource lifetime and the actual enabled operation.
func ReadNativeEnabledKnowledgeByIDWithLedger(ctx context.Context, original any, composition types.NativeEnabledDocumentComposition, id string) (*types.Knowledge, func() access.NativeEnabledLedgerSnapshot, error) {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return nil, nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return access.ReadNativeEnabledKnowledgeByIDWithLedger(ctx, r.db, composition, id)
}

func ReadNativeEnabledKnowledgeByID(ctx context.Context, original any, composition types.NativeEnabledDocumentComposition, id string) (*types.Knowledge, error) {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return access.ReadNativeEnabledKnowledgeByID(ctx, r.db, composition, id)
}
