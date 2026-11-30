//go:build portal_tx_final_probe

package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fileadapter "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// PortalTxFinalProbe is an opt-in operator-only foundation, not a production
// optimizer. It owns no authorization cache, admitted target, or returned permit.
// Each Verify call begins a NEW read-only repeatable-read transaction. Call it
// again at each later consumer boundary; a previous nil result is not authority.
type PortalTxFinalProbe struct {
	db     *gorm.DB
	source *PortalMCPKnowledge
}

func NewPortalTxFinalProbe(db *gorm.DB, source *PortalMCPKnowledge) (*PortalTxFinalProbe, error) {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.ConnPool == nil ||
		db.Dialector == nil || db.Name() != "postgres" || source == nil ||
		source.Resolver == nil || !source.Resolver.Enabled || !source.Resolver.PublishedDefaults ||
		source.Resolver.Store == nil || source.Resolver.Directory == nil || source.Resolver.Public == nil ||
		source.Resolver.Documents == nil || source.Resolver.Employees == nil ||
		!types.PrivateKBGuardsEnabled(db) || !types.LegacyReadGuardsEnabled(db) {
		return nil, access.ErrTxFinalUnsupported
	}
	// An existing outer transaction could silently turn a late barrier into a
	// savepoint of an older snapshot. Accept only a root connection pool.
	if !access.PortalTxFinalProbeRootPool(db.Statement.ConnPool) {
		return nil, access.ErrTxFinalUnsupported
	}
	if source.personalRecovery == nil || source.personalRecovery.service == nil ||
		source.personalRecovery.store == nil {
		return nil, access.ErrTxFinalUnsupported
	}
	if ks, ok := source.personalRecovery.service.knowledge.(*knowledgeService); !ok || ks == nil {
		return nil, access.ErrTxFinalUnsupported
	}
	// Factory construction does not query, preload, authorize or start workers.
	return &PortalTxFinalProbe{db: db, source: source}, nil
}

// Verify closes a fresh final verification invocation without exporting its
// transaction, context, copied target, source capability, or document content.
// This currently retains the original per-target predicates/SQL; it is NOT a
// bulk SQL optimization and does not claim a faster candidate pipeline.
// The RR point is the first snapshot-taking SELECT, not BEGIN. This point DOES
// NOT replace the original fresh late checks: writers can commit after it.
// Filesystem proof is performed by the existing verifier and is not DB-atomic.
func (p *PortalTxFinalProbe) Verify(ctx context.Context, admitted []*access.PortalKBTarget) error {
	if p == nil || p.db == nil || p.source == nil || p.source.Resolver == nil ||
		len(admitted) == 0 || len(admitted) > 128 {
		return access.ErrTxFinalUnsupported
	}
	if !types.PortalTxFinalProbeContextSupported(ctx) {
		return access.ErrTxFinalUnsupported
	}
	if access.HasDocumentReadOutput(ctx) {
		// Exact source reads register closures in this inherited collector.
		// Until it has an invocation-owned adapter, never let a closure over
		// the RR graph escape into a later HTTP output check. Do not clear or
		// bypass the caller's existing collector/final output restriction.
		return access.ErrTxFinalUnsupported
	}
	if _, _, _, exact := types.ExactDocumentIdentity(ctx); exact {
		// Never inherit an exact-source callback closing over an older DB graph.
		return access.ErrTxFinalUnsupported
	}
	if _, _, _, _, exact := types.ExactPublishedDocumentIdentity(ctx); exact {
		return access.ErrTxFinalUnsupported
	}
	ctx = access.WithoutPortalReadFactReuse(access.WithoutPortalSnapshotReads(ctx))
	if err := p.verifyRR(ctx, admitted); err != nil {
		return err
	}
	// Mandatory original fresh late boundary, outside the RR snapshot. No
	// all-writer fence exists, so RR success alone is NOT a safe replacement.
	// Deliberately retain these costs; there is no SQL/performance saving claim.
	if err := validatePortalTargets(ctx, admitted); err != nil {
		return err
	}
	_, _, err := p.source.readablePortalDocumentIDs(ctx, admitted)
	return err
}

func (p *PortalTxFinalProbe) verifyRR(ctx context.Context, admitted []*access.PortalKBTarget) error {
	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		graph, err := p.bind(tx)
		if err != nil {
			return err
		}
		targets := make([]*access.PortalKBTarget, len(admitted))
		for i, original := range admitted {
			targets[i], err = access.RebindPortalFinalProbe(
				original, p.source.Resolver, graph.portal.Resolver,
			)
			if err != nil {
				return err
			}
		}
		// Keep the original complete target predicate and error propagation.
		if err := validatePortalTargets(ctx, targets); err != nil {
			return err
		}
		// Retain actual independent personal receipt/filesystem proof. The same
		// metadata read protocol may omit unverified personal publications, but
		// does not omit them from target authorization or invent a replacement.
		_, _, err = graph.portal.readablePortalDocumentIDs(ctx, targets)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

// txFinalAuthority has no route to an old service/repository owner. Only the
// final-read methods below are reachable; no worker, engine, model inference,
// resource mutation, or settings subscriber is constructed/exposed.
type txFinalAuthority struct {
	portal *PortalMCPKnowledge
	models interfaces.ModelService
}

func (p *PortalTxFinalProbe) bind(tx *gorm.DB) (*txFinalAuthority, error) {
	if tx == nil || tx.Config == nil || tx.Statement == nil || tx.Statement.ConnPool == nil || tx.Error != nil {
		return nil, access.ErrTxFinalUnsupported
	}
	if !access.PortalTxFinalProbeTransaction(tx.Statement.ConnPool) {
		return nil, access.ErrTxFinalUnsupported
	}
	return p.composeAuthority(tx)
}

// composeAuthority is package-private so isolated PG controls can compose the
// unchanged original predicate over a separate root connection. Operational
// callers only reach it through bind's owned-transaction check.
func (p *PortalTxFinalProbe) composeAuthority(tx *gorm.DB) (*txFinalAuthority, error) {
	users := repository.NewUserRepository(tx)
	keys, ok := repository.NewTenantAPIKeyRepository(tx).(interfaces.UserMCPAPIKeyRepository)
	if !ok {
		return nil, access.ErrTxFinalUnsupported
	}
	kbs := repository.NewKnowledgeBaseRepository(tx)
	knowledge := repository.NewKnowledgeRepository(tx)
	chunks := repository.NewChunkRepository(tx)
	tenants := repository.NewTenantRepository(tx)
	orgs := repository.NewOrganizationRepository(tx)
	members := NewTenantMemberService(repository.NewTenantMemberRepository(tx), nil,
		users, repository.NewAuthTokenRepository(tx))
	shares := NewKBShareService(repository.NewKBShareRepository(tx), orgs, kbs, knowledge, chunks, nil)
	agentRepo := repository.NewCustomAgentRepository(tx)
	agents := NewAgentShareService(repository.NewAgentShareRepository(tx),
		repository.NewTenantDisabledSharedAgentRepository(tx), orgs, agentRepo, users,
		repository.NewWebSearchProviderRepository(tx), kbs)
	store := repository.NewEnterpriseAccessRepository(tx)
	accounts := &repository.KnowHubPersonalUserVerifier{DB: tx}
	public := access.NewEnterprisePublicReader(access.EnterprisePublicOptions{
		Enabled: true, PortalPublishedDefault: true,
	}, store, accounts, chunks)
	base := &access.LiveDocumentBaseVerifier{
		Members: members, Keys: keys, KBs: kbs, Shares: shares, Agents: agents,
		EnterpriseScope: func(ctx context.Context, tenant uint64, kb string) error {
			grant, err := public.Authorize(ctx, kb)
			if err != nil {
				return err
			}
			if !grant.ResourceMatches(tenant, kb) {
				return access.ErrForbidden
			}
			return nil
		},
	}
	documents := access.NewDocumentReader(true, store, base, accounts)
	resolver := &access.PortalMCPResolver{
		Enabled: true, PublishedDefaults: true, Directory: store, Store: store,
		Public: public, Documents: documents, Employees: accounts,
	}
	settingsRepo := repository.NewSystemSettingRepository(tx)
	// Do not call NewSystemSettingService: it asynchronously preloads and applies
	// global side effects. This actual service remains unloaded, so its normal
	// read fallback uses only settingsRepo, with no inherited settings cache.
	settings := &systemSettingService{repo: settingsRepo}
	tenantService := NewTenantService(tenants, repository.NewStorageBackendRepository(tx))
	models := NewModelService(repository.NewModelRepository(tx), kbs, agentRepo, nil, nil, tenantService)
	model := models.(*modelService)
	model.modelPolicy = NewModelPolicyService(settings, model.repo, tenants)
	resources := NewResourceCatalog(repository.NewResourceRepository(tx))
	if p.source == nil || p.source.personalRecovery == nil || p.source.personalRecovery.service == nil {
		return nil, access.ErrTxFinalUnsupported
	}
	oldRecovery := p.source.personalRecovery
	oldKnowledge, ok := oldRecovery.service.knowledge.(*knowledgeService)
	if !ok || oldKnowledge == nil || oldRecovery.store == nil {
		return nil, access.ErrTxFinalUnsupported
	}
	files, err := fileadapter.RebindLocalFinalProbe(oldKnowledge.fileSvc, resources)
	if err != nil {
		return nil, fmt.Errorf("%w: local_file_graph", errors.Join(access.ErrTxFinalUnsupported, err))
	}
	// Only the concrete read subset used by exactPublicReadContext is built.
	// Missing mutation/task/remote dependencies are not exposed or called.
	ks := &knowledgeService{
		repo: knowledge, chunkRepo: chunks, tenantRepo: tenants, tenantService: tenantService,
		fileSvc: files, resourceCatalog: resources, modelService: models, kbShareService: shares,
		documentACL: NewDocumentReadPolicy(true, documents),
	}
	personal := &FeishuPersonalService{db: tx, settings: settingsRepo, knowledge: ks}
	recovery := &PersonalRecovery{
		service: personal, repo: repository.NewPersonalRecoveryRepository(tx),
		store: &personalManifestStore{root: oldRecovery.store.root}, shares: shares,
	}
	personal.recovery, ks.personalRecovery, model.personalRecovery = recovery, recovery, recovery
	portal := &PortalMCPKnowledge{
		Resolver: resolver, Knowledge: knowledge, Chunks: chunks,
		Wiki: &repository.PersonalWikiStore{DB: tx}, personalRecovery: recovery,
	}
	return &txFinalAuthority{portal: portal, models: models}, nil
}
