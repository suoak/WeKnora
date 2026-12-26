package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// PortalPublishedManifestRepository loads published KB evidence on a PostgreSQL root pool.
// This separate capability is NOT implemented by EnterpriseAccessRepository or
// its native owned transaction adapter. It is not wired to production readers
// until the manifest consumer slice is complete. Construction requires the
// actual PG dialector, a root sql.DB pool and all migrated visibility guards.
type PortalPublishedManifestRepository struct{ db *gorm.DB }

// NewPortalPublishedManifestRepository requires a root PostgreSQL pool with all visibility guards.
func NewPortalPublishedManifestRepository(db *gorm.DB) (*PortalPublishedManifestRepository, error) {
	if db == nil || db.Config == nil {
		return nil, types.ErrPortalManifestUnavailable
	}
	if _, ok := db.Dialector.(*postgres.Dialector); !ok {
		return nil, types.ErrPortalManifestUnavailable
	}
	if _, ok := db.ConnPool.(*sql.DB); !ok {
		return nil, types.ErrPortalManifestUnavailable
	}
	if db.Statement != nil {
		if _, ok := db.Statement.ConnPool.(*sql.DB); !ok {
			return nil, types.ErrPortalManifestUnavailable
		}
	}
	if !types.AssetLifecycleGuardsEnabled(db) || !types.LegacyReadGuardsEnabled(db) ||
		!types.PrivateKBGuardsEnabled(db) ||
		!types.EvaluationCorpusGuardsEnabled(db) {
		return nil, types.ErrPortalManifestUnavailable
	}
	return &PortalPublishedManifestRepository{db: db}, nil
}

var _ types.PortalPublishedManifestStore = (*PortalPublishedManifestRepository)(nil)

// LoadPortalPublishedManifest reads a fresh KB inventory and authorization fence.
func (r *PortalPublishedManifestRepository) LoadPortalPublishedManifest(
	ctx context.Context,
	req types.PortalManifestRequest,
) (*types.PortalKBManifest, error) {
	c, err := r.read(ctx, req, nil)
	if err != nil {
		return nil, err
	}
	return c.Manifest, nil
}

// CheckPortalManifestDocuments requires all requested documents to be live and readable.
func (r *PortalPublishedManifestRepository) CheckPortalManifestDocuments(
	ctx context.Context,
	req types.PortalManifestRequest,
	ids []string,
) (*types.PortalManifestDocumentCheck, error) {
	if len(ids) == 0 || len(ids) > access.MaxDocumentAllowSet {
		return nil, access.ErrForbidden
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || strings.TrimSpace(id) != id || seen[id] {
			return nil, access.ErrForbidden
		}
		seen[id] = true
	}
	return r.read(ctx, req, ids)
}

// Nullable typed policy fields distinguish no row, SQL NULL and empty strings.
// Never normalize a raw deny against an approval ResourceVersion.
type manifestPolicy struct {
	Target                                                     string
	State, Policy, ContentClass, SourceACLState                *string
	InheritNewOrdinary                                         *bool
	Revision                                                   *int64
	ProposedBy, ReviewedBy, UpdatedBy, Reason, ResourceVersion *string
	ReviewedAt, UpdatedAt                                      *time.Time
}

func (p *manifestPolicy) blocked() bool {
	if p == nil {
		return false
	}
	value := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	return types.ExplicitPortalPublicBlock(
		types.EnterprisePolicy{
			State:          value(p.State),
			Policy:         value(p.Policy),
			ContentClass:   value(p.ContentClass),
			SourceACLState: value(p.SourceACLState),
		},
	)
}

func manifestPolicyJSON(alias, column string) string {
	return `CASE WHEN ` + alias + `.` + column + ` IS NULL THEN NULL ELSE jsonb_build_object(
 'Target',` + alias + `.` + column + `::text,'State',` + alias + `.state,'Policy',` + alias + `.policy,
 'ContentClass',` + alias + `.content_class,'SourceACLState',` + alias + `.source_acl_state,
 'InheritNewOrdinary',` + alias + `.inherit_new_ordinary,'Revision',` + alias + `.revision,
 'ProposedBy',` + alias + `.proposed_by,'ReviewedBy',` + alias + `.reviewed_by,'ReviewedAt',` + alias + `.reviewed_at,
 'UpdatedBy',` + alias + `.updated_by,'UpdatedAt',` + alias + `.updated_at,'Reason',` + alias + `.reason,
 'ResourceVersion',` + alias + `.resource_version) END`
}

type manifestMember struct {
	ID, TenantID uint64
	Role, Status string
	Deleted      bool
}
type manifestScope struct {
	ID, TenantID, TenantScopeID uint64
	Mode, KBID, SourceType      string
	ShareID                     *string
}
type manifestCredential struct {
	types.EnterpriseCredential
	PersonalScopeMode string
	KeyFingerprint    string
	CreatedAt         *time.Time
	KeyTenantID       *uint64
	KnowledgeBaseIDs  types.StringArray
}
type manifestAnchor struct {
	UserID                                     string
	UserActive                                 bool
	UserPhysical                               string
	Credential                                 manifestCredential
	TenantID                                   uint64
	KBID, KBType, TenantStatus, PortalStatus   string
	KBTemporary                                bool
	KBPhysical, TenantPhysical, PortalPhysical string
	Space, KB                                  *manifestPolicy
	Private, Evaluation, ManagedSource         bool
	CallerMember                               bool
	SourceIdentityInvalid                      bool
	MemberFacts                                []manifestMember
	TenantScopes, KBScopes                     []manifestScope
	Sources                                    []manifestSource
}

type manifestSource struct {
	ID               string
	State            *string
	Connector, Owner string
	Deleted          bool
	Created          string
}
type manifestLifecycle struct {
	State     *string
	Version   *int64
	UpdatedAt *time.Time
}
type manifestDocument struct {
	ID                                       string
	TenantID                                 uint64
	KBID                                     string
	Type, ParseStatus, EnableStatus, Channel *string
	Generation                               *int64
	Incarnation                              *string
	UpdatedAt                                *time.Time
	Policy                                   *manifestPolicy
	Lifecycle                                *manifestLifecycle
	DataSourceID                             *string
	Sources                                  []manifestSource
	ExactReceipt                             bool
	Readable                                 bool
}

// Reconstruct the ordinary classification independently from the SQL boolean.
// This is defense in depth and gives the raw/visible/HOLD/readable contracts a
// small, testable boundary. It is not a substitute for real PG differential tests.
func (d *manifestDocument) readableFor(req types.PortalManifestRequest) (bool, error) {
	if d == nil || d.ID == "" || d.TenantID != req.TenantID || d.KBID != req.KBID || d.Generation == nil ||
		*d.Generation <= 0 ||
		d.Incarnation == nil ||
		len(*d.Incarnation) != 32 ||
		d.UpdatedAt == nil ||
		d.UpdatedAt.IsZero() ||
		d.Policy.blocked() {
		return false, access.ErrForbidden
	}
	value := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	if value(d.Type) != "file" && value(d.Type) != types.KnowledgeTypeManual ||
		value(d.ParseStatus) != types.ParseStatusCompleted ||
		value(d.EnableStatus) != "enabled" ||
		value(d.Channel) == "feishu_personal" ||
		d.ExactReceipt {
		return false, nil
	}
	if d.Lifecycle != nil && value(d.Lifecycle.State) != "active" {
		return false, nil
	}
	for _, s := range d.Sources {
		if value(s.State) == "revoked" {
			return false, nil
		}
	}
	return true, nil
}

// SQL owns visibility, not the manifest count. The whole-KB HOLD relation is
// ALL non-deleted inventory, including disabled/failed/non-ordinary documents.
// Inventory intentionally has no tenant WHERE that could hide bad ownership.
const manifestInventory = ` FROM knowledges k
 LEFT JOIN document_access_epochs e ON e.knowledge_id=k.id
 LEFT JOIN knowledge_access_policies p ON p.knowledge_id=k.id
 LEFT JOIN knowledge_asset_lifecycles l ON l.tenant_id=k.tenant_id AND
   l.knowledge_id=k.id
 WHERE k.knowledge_base_id=? AND k.deleted_at IS NULL`

const manifestReadable = `k.type IN ('file','manual') AND k.parse_status='completed' AND
   k.enable_status='enabled'
 AND k.channel IS DISTINCT FROM 'feishu_personal'
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops receipt WHERE
   receipt.scope='personal_exact_receipt_v1' AND receipt.scope_id=k.id)
 AND NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles life WHERE
   life.tenant_id=k.tenant_id AND life.knowledge_id=k.id AND life.state<>'active')
 AND NOT EXISTS(SELECT 1 FROM feishu_legacy_resources legacy WHERE
   legacy.knowledge_id=k.id AND legacy.knowledge_base_id=k.knowledge_base_id AND
   legacy.state='revoked')
 AND NOT EXISTS(SELECT 1 FROM data_sources source WHERE
   source.id=k.metadata->>'datasource_id' AND
   source.knowledge_base_id=k.knowledge_base_id AND
   source.legacy_access_state='revoked')`

const manifestBlockedPolicy = `(p.state='revoked' OR p.policy IN ('restricted','mcp_blocked','deny') OR
   p.content_class='mixed' OR p.source_acl_state='revoked')`

func (r *PortalPublishedManifestRepository) read(
	ctx context.Context,
	req types.PortalManifestRequest,
	ids []string,
) (*types.PortalManifestDocumentCheck, error) {
	return r.readAndConsume(ctx, req, ids, nil)
}

// consume is repository-owned and runs only after the complete preflight/fence
// in this same transaction. It must never call a network/model adapter.
func (r *PortalPublishedManifestRepository) readAndConsume(
	ctx context.Context,
	req types.PortalManifestRequest,
	ids []string,
	consume func(*gorm.DB, *types.PortalKBManifest) error,
) (*types.PortalManifestDocumentCheck, error) {
	if ctx == nil {
		return nil, access.ErrForbidden
	}
	if r == nil || !req.Valid() {
		return nil, types.ErrPortalManifestUnavailable
	}
	// Recheck construction invariants; never accept an owned tx through a copy.
	if _, err := NewPortalPublishedManifestRepository(r.db); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(access.WithoutPortalSnapshotReads(ctx), time.Second)
	defer cancel()
	result := &types.PortalManifestDocumentCheck{MatchedIDs: []string{}}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) (readErr error) {
		if err := checkDocumentEpochCoverage(tx); err != nil {
			return err
		}
		a, err := readManifestAnchor(tx, req)
		if err != nil {
			return err
		}
		// Full aggregate first: one result row; no old snapshot, full ID list,
		// body, title, source credential, or chunk content is hydrated.
		counts := `SELECT count(*) AS live_doc_count,
 count(*) FILTER (WHERE k.id='' OR k.tenant_id IS NULL OR k.tenant_id<>?) AS
   invalid_identity_count,
 count(*) FILTER (WHERE e.knowledge_id IS NULL OR e.generation IS NULL OR
   e.generation<=0 OR e.incarnation IS NULL OR length(e.incarnation)<>32 OR
   k.updated_at IS NULL OR NOT isfinite(k.updated_at) OR k.updated_at<=TIMESTAMPTZ
   '0001-01-01 00:00:00+00') AS missing_or_invalid_epoch_count,
 count(*) FILTER (WHERE ` + manifestBlockedPolicy + `) AS blocked_document_count,
 count(*) FILTER (WHERE ` + manifestReadable + `) AS readable_doc_count` + manifestInventory
		// GORM Scan clears a struct before populating selected columns. Keep
		// aggregate results separate from the request and evidence bindings.
		var live, invalid, badEpoch, blocked, readableCount int64
		if err := tx.Raw(counts, req.TenantID, req.KBID).Row().Scan(
			&live, &invalid, &badEpoch, &blocked, &readableCount,
		); err != nil {
			return err
		}
		m := &types.PortalKBManifest{
			Version:                    types.PortalPublishedManifestVersion,
			Kind:                       types.PortalEvidencePublishedManifest,
			UserID:                     req.UserID,
			KeyID:                      req.KeyID,
			TenantID:                   req.TenantID,
			CallerTenantID:             req.CallerTenantID,
			KBID:                       req.KBID,
			LiveDocCount:               live,
			InvalidIdentityCount:       invalid,
			MissingOrInvalidEpochCount: badEpoch,
			BlockedDocumentCount:       blocked,
			ReadableDocCount:           readableCount,
		}
		var invalidChunks int64
		if err := tx.Raw(`SELECT count(*) FROM chunks c LEFT JOIN knowledges k ON k.id=c.knowledge_id
 WHERE c.knowledge_base_id=? AND c.deleted_at IS NULL AND
 (k.id IS NULL OR k.deleted_at IS NOT NULL OR
   k.knowledge_base_id<>c.knowledge_base_id OR k.tenant_id<>? OR c.tenant_id<>? OR
   c.tenant_id IS NULL)`, req.KBID, req.TenantID, req.TenantID).Scan(&invalidChunks).Error; err != nil {
			return err
		}
		m.InvalidIdentityCount += invalidChunks
		// ValidFor also needs a completed digest; reject integrity before stream.
		if m.LiveDocCount > req.MaxDocuments || m.InvalidIdentityCount != 0 || m.MissingOrInvalidEpochCount != 0 ||
			m.BlockedDocumentCount != 0 {
			return access.ErrForbidden
		}
		h := sha256.New()
		encoder := json.NewEncoder(h)
		if err := encodeManifestFact(encoder, a); err != nil {
			return err
		}
		wanted := make(map[string]bool, len(ids))
		for _, id := range ids {
			wanted[id] = true
		}
		rows, err := tx.Raw(`SELECT jsonb_build_object(
 'ID',k.id,'TenantID',k.tenant_id,'KBID',k.knowledge_base_id,'Type',k.type,
 'ParseStatus',k.parse_status,'EnableStatus',k.enable_status,'Channel',k.channel,
 'Generation',e.generation,'Incarnation',e.incarnation,'UpdatedAt',k.updated_at,
 'Policy',`+manifestPolicyJSON("p", "knowledge_id")+`,
 'Lifecycle',CASE WHEN l.knowledge_id IS NULL THEN NULL ELSE
   jsonb_build_object('State',l.state,'Version',l.version,'UpdatedAt',l.updated_at)
   END,
 'DataSourceID',k.metadata->>'datasource_id',
 'Sources',ARRAY(SELECT jsonb_build_object('ID',d.id,'State',d.legacy_access_state,
   'Connector',d.type,'Owner',d.owner_user_id,'Deleted',d.deleted_at IS NOT NULL,
   'Created',extract(epoch from d.created_at)::text) FROM data_sources d WHERE
   d.id=k.metadata->>'datasource_id' AND d.knowledge_base_id=k.knowledge_base_id
   ORDER BY d.id),
 'ExactReceipt',EXISTS(SELECT 1 FROM task_pending_ops receipt WHERE
   receipt.scope='personal_exact_receipt_v1' AND receipt.scope_id=k.id),
 'Readable',(`+manifestReadable+`))`+manifestInventory+` ORDER BY k.id`, req.KBID).Rows()
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := rows.Close(); closeErr != nil {
				readErr = errors.Join(readErr, closeErr)
			}
		}()
		var count, readable int64
		for rows.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var data []byte
			if err := rows.Scan(&data); err != nil {
				return err
			}
			var d manifestDocument
			if err := json.Unmarshal(data, &d); err != nil {
				return err
			}
			liveReadable, err := d.readableFor(req)
			if err != nil {
				return err
			}
			if liveReadable != d.Readable {
				return access.ErrForbidden
			}
			if err := encodeManifestFact(encoder, &d); err != nil {
				return err
			}
			count++
			if d.Readable {
				readable++
				if wanted[d.ID] {
					result.MatchedIDs = append(result.MatchedIDs, d.ID)
				}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if count != m.LiveDocCount || readable != m.ReadableDocCount {
			return access.ErrForbidden
		}
		m.Digest = hex.EncodeToString(h.Sum(nil))
		if !m.ValidFor(req) || len(result.MatchedIDs) != len(ids) {
			return access.ErrForbidden
		}
		result.Manifest = m
		if consume != nil {
			return consume(tx, m)
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// No unescaped delimiters, session-timezone text, SQL concatenated row hashes,
// sums/max approximations or cross-transaction batches enter this typed fence.
func encodeManifestFact(e *json.Encoder, fact any) error {
	utc := func(t **time.Time) {
		if *t != nil {
			normalized := (*t).UTC()
			*t = &normalized
		}
	}
	policyUTC := func(p *manifestPolicy) {
		if p != nil {
			utc(&p.UpdatedAt)
			utc(&p.ReviewedAt)
		}
	}
	switch v := fact.(type) {
	case *manifestAnchor:
		utc(&v.Credential.CreatedAt)
		utc(&v.Credential.RevokedAt)
		utc(&v.Credential.ExpiresAt)
		policyUTC(v.Space)
		policyUTC(v.KB)
	case *manifestDocument:
		utc(&v.UpdatedAt)
		policyUTC(v.Policy)
		if v.Lifecycle != nil {
			utc(&v.Lifecycle.UpdatedAt)
		}
	}
	return e.Encode(fact)
}

func readManifestAnchor(tx *gorm.DB, req types.PortalManifestRequest) (*manifestAnchor, error) {
	// Formal Personal composition uses KnowHubPersonalUserVerifier: account
	// eligibility is active/non-deleted user + authenticated user_mcp identity,
	// not SourceID employment/ownership. The Reader still invokes that live
	// collaborator; this transaction independently rereads its local account
	// fact along with credential/member/publication facts below.
	// A usage touch also changes updated_at and xmin. Bind the credential
	// to its authorization facts and rotation fingerprint, never its usage.
	// Keep creation identity and explicit scope rows in the fence.
	query := `SELECT jsonb_build_object(
 'UserID',u.id,'UserActive',u.is_active,'UserPhysical',extract(epoch from
   u.created_at)::text,
 'Credential',jsonb_build_object('ID',a.id,'OwnerUserID',a.owner_user_id,'ScopeType',
   a.scope_type,'Capabilities',a.capabilities,'RevokedAt',a.revoked_at,'ExpiresAt',
   a.expires_at,'FullAccess',a.full_access,'PersonalScopeMode',a.personal_scope_mode,
   'KeyTenantID',a.tenant_id,
 'KeyFingerprint',encode(sha256(convert_to(a.key_hash,'UTF8')),'hex'),'CreatedAt',
   a.created_at,'KnowledgeBaseIDs',a.knowledge_base_ids),
 'TenantID',b.tenant_id,'KBID',b.id,'KBType',b.type,'KBTemporary',b.is_temporary,
 'TenantStatus',t.status,'PortalStatus',pc.status,'KBPhysical',b.xmin::text,
   'TenantPhysical',t.xmin::text,'PortalPhysical',pc.xmin::text,
 'Space',` + manifestPolicyJSON("sp", "tenant_id") + `,'KB',` + manifestPolicyJSON("bp", "knowledge_base_id") + `,
 'Private',EXISTS(SELECT 1 FROM feishu_private_kbs p WHERE p.kb_id=b.id),
 'Evaluation',EXISTS(SELECT 1 FROM evaluation_runs e WHERE e.tenant_id=b.tenant_id
   AND e.kb_id=b.id),
 'ManagedSource',EXISTS(SELECT 1 FROM data_sources d WHERE d.knowledge_base_id=b.id
   AND d.legacy_access_state IS DISTINCT FROM 'unmanaged') OR EXISTS(SELECT 1 FROM
   feishu_legacy_resources l WHERE l.knowledge_base_id=b.id),
 'SourceIdentityInvalid',EXISTS(SELECT 1 FROM data_sources d WHERE
   d.knowledge_base_id=b.id AND (d.tenant_id IS NULL OR d.tenant_id<>b.tenant_id)),
 'CallerMember',EXISTS(SELECT 1 FROM tenant_members member JOIN tenants
   caller_tenant ON caller_tenant.id=member.tenant_id AND
   caller_tenant.status='active' AND caller_tenant.deleted_at IS NULL WHERE
   member.user_id=u.id AND member.tenant_id=? AND member.status='active' AND
   member.deleted_at IS NULL AND member.role IN ('owner','admin','contributor',
   'viewer')),
 'MemberFacts',ARRAY(SELECT jsonb_build_object('ID',m.id,'TenantID',m.tenant_id,
   'Role',m.role,'Status',m.status,'Deleted',m.deleted_at IS NOT NULL) FROM
   tenant_members m WHERE m.user_id=u.id ORDER BY m.id),
 'TenantScopes',ARRAY(SELECT jsonb_build_object('ID',s.id,'TenantID',s.tenant_id,
   'Mode',s.kb_scope_mode) FROM api_key_tenant_scopes s WHERE s.api_key_id=a.id
   ORDER BY s.id),
 'KBScopes',ARRAY(SELECT jsonb_build_object('ID',s.id,'TenantID',s.tenant_id,
   'TenantScopeID',s.api_key_tenant_scope_id,'KBID',s.knowledge_base_id,'SourceType',
   s.source_type,'ShareID',s.kb_share_id) FROM api_key_kb_scopes s WHERE
   s.api_key_id=a.id ORDER BY s.id),
 'Sources',ARRAY(SELECT jsonb_build_object('ID',d.id,'State',d.legacy_access_state,
   'Connector',d.type,'Owner',d.owner_user_id,'Deleted',d.deleted_at IS NOT NULL,
   'Created',extract(epoch from d.created_at)::text) FROM data_sources d WHERE
   d.knowledge_base_id=b.id ORDER BY d.id))
 FROM knowledge_bases b JOIN tenants t ON t.id=b.tenant_id AND t.deleted_at IS NULL
 JOIN users u ON u.id=? AND u.deleted_at IS NULL JOIN tenant_api_keys a ON a.id=?
 LEFT JOIN tenant_portal_configs pc ON pc.tenant_id=b.tenant_id
 LEFT JOIN enterprise_space_policies sp ON sp.tenant_id=b.tenant_id
 LEFT JOIN kb_publication_policies bp ON bp.knowledge_base_id=b.id
 WHERE b.id=? AND b.tenant_id=? AND b.deleted_at IS NULL AND a.key_hash IS NOT NULL
   AND a.key_hash<>''`
	var data []byte
	if err := tx.Raw(query,
		req.CallerTenantID, req.UserID, req.KeyID, req.KBID, req.TenantID,
	).Row().Scan(&data); err != nil {
		return nil, err
	}
	var a manifestAnchor
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, err
	}
	if !a.validFor(req, time.Now()) {
		return nil, access.ErrForbidden
	}
	return &a, nil
}

func (a *manifestAnchor) validFor(req types.PortalManifestRequest, now time.Time) bool {
	if a == nil {
		return false
	}
	k := a.Credential
	s := types.TenantAPIKeyScope{ScopeType: k.ScopeType, Capabilities: k.Capabilities}
	if a.UserID != req.UserID ||
		!a.UserActive ||
		k.ID != req.KeyID ||
		k.OwnerUserID == nil ||
		*k.OwnerUserID != req.UserID ||
		k.ScopeType != types.APIKeyScopeUserMCP ||
		k.FullAccess ||
		k.RevokedAt != nil ||
		(k.ExpiresAt != nil &&
			!now.Before(*k.ExpiresAt)) ||
		k.PersonalScopeMode != "dynamic_all" ||
		!s.HasCapability(types.APIKeyCapabilityRetrieve) ||
		!s.HasCapability(types.APIKeyCapabilityEnterpriseRetrieve) ||
		a.TenantID != req.TenantID || a.KBID != req.KBID || a.KBType != "document" || a.KBTemporary ||
		a.TenantStatus != "active" ||
		a.PortalStatus != "published" ||
		a.Private ||
		a.Evaluation ||
		a.ManagedSource ||
		a.SourceIdentityInvalid ||
		!a.CallerMember ||
		a.Space.blocked() ||
		a.KB.blocked() {
		return false
	}
	return true
}
