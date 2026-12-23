package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type webSubjectQueryCounter struct {
	logger.Interface
	selects        int
	documentProofs int
}

func (c *webSubjectQueryCounter) Trace(_ context.Context, _ time.Time, sql func() (string, int64), _ error) {
	query, _ := sql()
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "SELECT") {
		c.selects++
	}
	if strings.Contains(strings.ReplaceAll(query, " ", ""), "parse_status,enable_status,channel") {
		c.documentProofs++
	}
}

func TestWebDocumentExactSubjectProjectionExceedsAggregateCapWithConstantQueries(t *testing.T) {
	f := fixture.New(t)
	require.NoError(
		t,
		f.DB.Exec("INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('A',99,'viewer','active')").Error,
	)
	var rows []*types.Knowledge
	for i := 0; i < 2050; i++ {
		rows = append(rows, &types.Knowledge{
			ID: fmt.Sprintf("large-%04d", i), TenantID: 99,
			KnowledgeBaseID: "public-kb", Type: "file", Title: "Large", Channel: "web",
			ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled",
		})
	}
	require.NoError(t, f.DB.Create(rows[0]).Error)
	counter := &webSubjectQueryCounter{Interface: logger.Default.LogMode(logger.Silent)}
	db := f.DB.Session(&gorm.Session{Logger: counter})
	store := repository.NewEnterpriseAccessRepository(db)
	ctx := fixture.Web("A", 1)
	resolver := access.NewWebWorkspaceAccessResolver(webDocIntegrationUsers{db},
		webDocIntegrationMembers{db}, webDocIntegrationTenants{db})
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	lookup := store.WebMemberPolicyLookup(ws, 99)
	kb, err := lookup.GetKnowledgeBaseByIDOnly(ctx, "public-kb")
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup, nil)
	require.NoError(t, err)
	target, err := access.NewWebMemberTextTarget(ctx, scope, kb, store)
	require.NoError(t, err)
	counter.selects = 0
	require.NoError(t, target.CheckDocumentID(ctx, "large-0000"))
	small := counter.selects
	require.NoError(t, f.DB.CreateInBatches(rows[1:], 100).Error)
	counter.selects = 0
	require.NoError(t, target.CheckDocumentID(ctx, "large-2049"))
	first := counter.selects
	require.Equal(t, small, first, "growing beyond2048 does not change the exact projection query count")
	require.Less(t, first, 80, "bounded live namespace checks plus exact document projection")
	counter.selects = 0
	require.NoError(t, target.CheckDocumentID(ctx, "large-0000"))
	require.Equal(t, first, counter.selects, "query count is independent of document position/KB size")
	// The exact projection is also used through an independently issued org
	// share, with the original recipient role and immutable Caller retained.
	require.NoError(t, db.Exec("UPDATE tenant_members SET role='owner' WHERE user_id='B' AND tenant_id=99").Error)
	require.NoError(
		t,
		db.Create(&types.Organization{ID: "large-org", Name: "Large", OwnerID: "B", OwnerTenantID: 99}).Error,
	)
	for _, member := range []types.OrganizationTenantMember{
		{ID: "large-source", OrganizationID: "large-org", TenantID: 99, Role: types.OrgRoleAdmin},
		{ID: "large-recipient", OrganizationID: "large-org", TenantID: 1, Role: types.OrgRoleViewer},
	} {
		require.NoError(t, db.Create(&member).Error)
	}
	require.NoError(t, db.Create(&types.KnowledgeBaseShare{
		ID: "large-share", KnowledgeBaseID: kb.ID,
		OrganizationID: "large-org", SharedByUserID: "B", SourceTenantID: 99, Permission: types.OrgRoleViewer,
	}).Error)
	knowledgeRows := repository.NewKnowledgeRepository(db)
	shares := NewKBShareService(repository.NewKBShareRepository(db), repository.NewOrganizationRepository(db),
		repository.NewKnowledgeBaseRepository(db), knowledgeRows, repository.NewChunkRepository(db), nil)
	sharedGrant, err := access.ResolveWebSharedRead(ctx, ws, 1, kb, store.WebSharedPolicyLookup(), shares, nil)
	require.NoError(t, err)
	sharedTarget, err := sharedGrant.TextTarget(ctx, store)
	require.NoError(t, err)
	require.NoError(t, sharedTarget.CheckDocumentID(ctx, "large-2049"))
	require.NoError(t, db.Exec("UPDATE users SET is_active=false WHERE id='B'").Error)
	require.Error(t, sharedTarget.CheckDocumentID(ctx, "large-2049"), "source owner account revocation remains live")
	require.NoError(t, db.Exec("UPDATE knowledges SET knowledge_base_id='unknown-kb' WHERE id='large-2049'").Error)
	require.Error(t, target.CheckDocumentID(ctx, "large-2049"), "fresh exact owner binding rejects moves")
}

func TestWebDocumentSubjectFactsUseBothOperationsAndRevokeDuringClockIO(t *testing.T) {
	f, a, counted := newWebClockFixture(t)
	ctx := fixture.Web("A", 1)
	require.NoError(
		t,
		f.DB.Exec("INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('A',99,'viewer','active')").Error,
	)
	targets, _, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "current_kb", KBID: "private-kb"})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	target := targets[0].grant
	require.Error(t, target.CheckDocumentID(ctx, "sensitive"))
	var extraChunks []*types.Chunk
	for i := 1; i <= 520; i++ {
		extraChunks = append(extraChunks, &types.Chunk{
			ID: fmt.Sprintf("subject-chunk-%03d", i), TenantID: 99,
			KnowledgeBaseID: "private-kb", KnowledgeID: "sensitive", ChunkIndex: i,
			ChunkType: types.ChunkTypeText, Content: "persisted subject text", IsEnabled: true,
		})
	}
	require.NoError(t, f.DB.CreateInBatches(extraChunks, 100).Error)
	f.Approve(t, "knowledge", "sensitive", "restricted", "mixed")
	facts, err := f.Store.LoadWebDocumentReadFacts(ctx, target, "sensitive")
	require.NoError(t, err)
	version := facts.Snapshot.Documents[0].CurrentVersion
	for _, operation := range []types.DocumentOperation{types.DocumentRead, types.DocumentSearch} {
		_, err := f.Store.ChangeDocumentSubjectGrant(ctx, types.DocumentGrantChange{
			DocumentSubjectGrant: types.DocumentSubjectGrant{
				KnowledgeID: "sensitive", UserID: "A", Operation: operation,
				State: "approved", Revision: 0, ResourceVersion: version,
			},
			ActorID: "reviewer", Reason: "synthetic exact operation grant",
		})
		require.NoError(t, err)
	}
	require.NoError(t, target.CheckDocumentID(ctx, "sensitive"))
	row, _, err := a.document(ctx, target, "sensitive")
	require.NoError(t, err)
	config, err := f.Store.LoadWebRetrievalConfig(ctx, target)
	require.NoError(t, err)
	hit, err := a.hit(ctx, target, config, row, nil, "")
	require.NoError(t, err)
	counted.after = func() {
		require.NoError(t, f.DB.Exec(`UPDATE document_subject_grants SET state='revoked'
WHERE knowledge_id='sensitive' AND user_id='A' AND operation='search'`).Error)
	}
	out, reasons := a.projectContentTimes(ctx, []WebDocumentHit{hit})
	require.Empty(t, out, "a revoked search grant discards both the document and its clock")
	require.Contains(t, reasons, "revoked_or_changed")
}

func TestWebDocumentRankFactBatchIsBoundedAndNeverBecomesBodyAuthority(t *testing.T) {
	f, a, _ := newWebClockFixture(t)
	require.NoError(t, f.DB.Exec(
		"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('A',99,'viewer','active')").Error)
	ctx := fixture.Web("A", 1)
	targets, _, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "current_kb", KBID: "public-kb"})
	require.NoError(t, err)
	target := targets[0].grant
	var ids []string
	for i := range 64 {
		id := fmt.Sprintf("batch-hint-%02d", i)
		ids = append(ids, id)
		require.NoError(t, f.DB.Create(&types.Knowledge{
			ID: id, TenantID: 99,
			KnowledgeBaseID: "public-kb", Type: "file", ParseStatus: types.ParseStatusCompleted,
			EnableStatus: "enabled", Channel: "web",
		}).Error)
	}
	queries := 0
	require.NoError(t, f.DB.Callback().Query().After("gorm:query").Register("web_rank_fact_count", func(*gorm.DB) {
		queries++
	}))
	t.Cleanup(func() { _ = f.DB.Callback().Query().Remove("web_rank_fact_count") })
	queries = 0
	_, err = f.Store.LoadWebDocumentReadFactsBatch(ctx, target, ids[:1])
	require.NoError(t, err)
	one := queries
	queries = 0
	facts, err := f.Store.LoadWebDocumentReadFactsBatch(ctx, target, ids)
	require.NoError(t, err)
	require.Len(t, facts, 64)
	require.Equal(t, one, queries, "one and64 exact facts use the same number of metadata queries")
	t.Logf("real repository exact rank facts query count: one=%d sixty_four=%d", one, queries)
	allowed, err := target.FilterDocumentRankHints(ctx, ids, facts)
	require.NoError(t, err)
	require.Len(t, allowed, 64)
	_, err = f.Store.LoadWebDocumentReadFactsBatch(ctx, target, append(ids, "extra"))
	require.Error(t, err)
	_, err = f.Store.LoadWebDocumentReadFactsBatch(ctx, target, []string{ids[0], ids[0]})
	require.Error(t, err)
	require.NoError(t, f.DB.Exec("UPDATE knowledges SET knowledge_base_id='public-two' WHERE id=?", ids[0]).Error)
	_, _, err = a.document(ctx, target, ids[0])
	require.Error(t, err, "a rank hint cannot authorize a moved document body")
	fresh, err := f.Store.LoadWebDocumentReadFactsBatch(ctx, target, ids)
	require.NoError(t, err)
	require.Len(t, fresh, 63, "one moved/deleted candidate cannot erase healthy facts")
	require.NotContains(t, fresh, ids[0])
	require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='A'").Error)
	_, err = target.FilterDocumentRankHints(ctx, ids, facts)
	require.Error(t, err, "live parent account revocation defeats captured metadata facts")
}
