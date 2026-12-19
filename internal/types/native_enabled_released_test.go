package types

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// buildReleasedTokenForTest builds a sealed released token whose expected KB
// set is exactly ids and whose scratch scope carries the same kb entries.
func buildReleasedTokenForTest(ids ...string) *NativeEnabledReleasedToken {
	kb := make(map[string]bool, len(ids))
	docs := map[string]string{}
	for _, id := range ids {
		kb[id] = true
	}
	scratch := &legacyReadScope{kb: kb, metadata: map[string]bool{}, documents: docs}
	return &NativeEnabledReleasedToken{binding: &NativeDefaultLegacyObservationBinding{original: scratch}, scratch: scratch}
}

func argStrings(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

func TestNativeEnabledReleasedScalarBoundValues(t *testing.T) {
	alive := `SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)`
	tok := buildReleasedTokenForTest("public-two")
	// Exact SQL with the right bound KB is admitted.
	require.True(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedAlive, "", "public-two", alive, []any{"public-two"}))
	// Same SQL with a different bound KB is refused.
	require.False(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedAlive, "", "public-two", alive, []any{"other-kb"}))
	// Same SQL with empty KB is refused.
	require.False(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedAlive, "", "", alive, []any{""}))
	// Nil token refuses everything.
	require.False(t, CheckNativeEnabledReleasedScalar(nil, NativeWikiNamespaceD1ReleasedAlive, "", "public-two", alive, []any{"public-two"}))
	// Wrong kind with otherwise valid SQL refuses.
	require.False(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedInvalid, "", "public-two", alive, []any{"public-two"}))

	// Invalid: flattened IN args must be the exact expected ID set.
	head := `SELECT EXISTS(SELECT 1 FROM (
 SELECT knowledge_base_id FROM feishu_legacy_resources
 UNION SELECT knowledge_base_id FROM data_sources WHERE type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'
 ) s LEFT JOIN knowledge_bases k ON k.id=s.knowledge_base_id LEFT JOIN tenants t ON t.id=k.tenant_id
 WHERE s.knowledge_base_id IN (`
	tail := `) AND (k.id IS NULL OR k.deleted_at IS NOT NULL OR t.id IS NULL OR t.status<>'active' OR t.deleted_at IS NOT NULL))`
	two := buildReleasedTokenForTest("kb-a", "kb-b")
	sqlTwo := head + "?,?" + tail
	require.True(t, CheckNativeEnabledReleasedScalar(two, NativeWikiNamespaceD1ReleasedInvalid, "", "", sqlTwo, []any{"kb-a", "kb-b"}))
	require.True(t, CheckNativeEnabledReleasedScalar(two, NativeWikiNamespaceD1ReleasedInvalid, "", "", sqlTwo, []any{"kb-b", "kb-a"}), "set order is not authority")
	// Same SQL with an unknown ID refuses.
	require.False(t, CheckNativeEnabledReleasedScalar(two, NativeWikiNamespaceD1ReleasedInvalid, "", "", sqlTwo, []any{"kb-a", "kb-x"}))
	// Same SQL with a duplicate ID refuses (length matches via missing one).
	require.False(t, CheckNativeEnabledReleasedScalar(two, NativeWikiNamespaceD1ReleasedInvalid, "", "", sqlTwo, []any{"kb-a", "kb-a"}))
	// Same SQL with a wrong placeholder count refuses.
	require.False(t, CheckNativeEnabledReleasedScalar(two, NativeWikiNamespaceD1ReleasedInvalid, "", "", head+"?"+tail, []any{"kb-a"}))
	// Non-string arg refuses.
	require.False(t, CheckNativeEnabledReleasedScalar(two, NativeWikiNamespaceD1ReleasedInvalid, "", "", sqlTwo, []any{"kb-a", 7}))

	// Denied: both flattened halves must be exact expected sets.
	dh := `SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id IN (`
	dm := `) AND state IN ('hold','revoked')) OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id IN (`
	dt := `) AND legacy_access_state IN ('hold','revoked'))`
	dsql := dh + "?" + dm + "?" + dt
	one := buildReleasedTokenForTest("kb-a")
	require.True(t, CheckNativeEnabledReleasedScalar(one, NativeWikiNamespaceD1ReleasedDenied, "", "", dsql, []any{"kb-a", "kb-a"}))
	// Two halves disagreeing refuses even though each is individually valid.
	require.False(t, CheckNativeEnabledReleasedScalar(two, NativeWikiNamespaceD1ReleasedDenied, "", "", dh+"?,?"+dm+"?,?"+dt, []any{"kb-a", "kb-b", "kb-a", "kb-a"}))
	// Wrong total count refuses.
	require.False(t, CheckNativeEnabledReleasedScalar(one, NativeWikiNamespaceD1ReleasedDenied, "", "", dsql, []any{"kb-a"}))
	// Wrong kind with denied SQL refuses.
	require.False(t, CheckNativeEnabledReleasedScalar(one, NativeWikiNamespaceD1ReleasedInvalid, "", "", dsql, []any{"kb-a", "kb-a"}))

	// Oversized expected ID set: >4096 entries refuses before any allocation.
	many := make([]string, 4097)
	for i := range many {
		many[i] = "k" + strings.Repeat("x", 8)
	}
	bigTok := buildReleasedTokenForTest(many...)
	require.False(t, CheckNativeEnabledReleasedScalar(bigTok, NativeWikiNamespaceD1ReleasedInvalid, "", "", head+"?"+tail, []any{"k"}))
	// Overlong ID (>256 bytes) in the scratch set refuses.
	over := buildReleasedTokenForTest(strings.Repeat("a", 257))
	require.False(t, CheckNativeEnabledReleasedScalar(over, NativeWikiNamespaceD1ReleasedInvalid, "", "", head+"?"+tail, []any{strings.Repeat("a", 257)}))
}

func TestNativeEnabledReleasedScalarRefusesOversizedInputBeforeAllocation(t *testing.T) {
	// releasedExpectedKBs must reject a poisoned scratch set above the frozen
	// ceilings without building a list; make sure the helper itself refuses.
	many := make(map[string]bool, 4097)
	for i := 0; i < 4097; i++ {
		many["kb-"+strconv.Itoa(i)] = true
	}
	scratch := &legacyReadScope{kb: many}
	tok := &NativeEnabledReleasedToken{binding: &NativeDefaultLegacyObservationBinding{original: scratch}, scratch: scratch}
	_, ok := releasedExpectedKBs(tok)
	require.False(t, ok, "over-4096 KB set must refuse before allocation")
}

func TestNativeEnabledReleasedReadSQLBoundValues(t *testing.T) {
	root := &gorm.DB{Config: &gorm.Config{}}
	tok := buildReleasedTokenForTest("kb-1")
	kb := "kb-1"
	ctx := context.Background()

	// Revocation: exact body with id == callID only.
	revOK := "SELECT EXISTS(SELECT 1 FROM knowledges asset_source WHERE asset_source.id=? AND NOT (" +
		mustAssetPredicate(t, root) + "))"
	require.True(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNRevocationSQL, "doc-1", kb, revOK, []any{"doc-1"}))
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNRevocationSQL, "doc-1", kb, revOK, []any{"doc-2"}), "wrong bound doc refuses with same SQL")
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNRevocationSQL, "", kb, revOK, []any{"doc-1"}), "empty call id refuses")

	// Local: kb must equal callKB.
	localOK := "SELECT EXISTS(SELECT 1 FROM knowledge_bases k\nJOIN tenants t ON t.id=k.tenant_id WHERE k.id=? AND k.deleted_at IS NULL\nAND t.status='active' AND t.deleted_at IS NULL)"
	require.True(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNLocalSQL, "", kb, localOK, []any{"kb-1"}))
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNLocalSQL, "", kb, localOK, []any{"kb-2"}))

	// Evaluation: without an installed evaluation schema guard the released
	// evaluation body is refused before any driver call.
	evalBody := "SELECT EXISTS(SELECT 1 FROM knowledge_bases checked_kb\n WHERE checked_kb.id=? AND NOT ())"
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNEvaluationSQL, "", kb, evalBody, []any{kb, "", uint64(0)}), "missing evaluation schema refuses")

	// Classification: 5-arg form binds id/scope/id/kb/kb exactly.
	const managedSQL = `EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id=?)
OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND
(type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'))`
	classOK := "SELECT\nEXISTS(SELECT 1 FROM knowledges WHERE id=? AND channel='feishu_personal') AS personal,\nEXISTS(SELECT 1 FROM task_pending_ops WHERE scope=? AND scope_id=?) AS exact_receipt,\n(" + managedSQL + ") AS managed"
	good := []any{"doc-1", PersonalExactReceiptScope, "doc-1", kb, kb}
	require.True(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNClassificationSQL, "doc-1", kb, classOK, good))
	badDoc := []any{"doc-2", PersonalExactReceiptScope, "doc-1", kb, kb}
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNClassificationSQL, "doc-1", kb, classOK, badDoc))
	badScope := []any{"doc-1", "other-scope", "doc-1", kb, kb}
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNClassificationSQL, "doc-1", kb, classOK, badScope))
	badKB := []any{"doc-1", PersonalExactReceiptScope, "doc-1", "kb-2", kb}
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNClassificationSQL, "doc-1", kb, classOK, badKB))
	// 2-arg managed-only form with both KB args exact.
	class2 := "SELECT (" + managedSQL + ") AS managed"
	require.True(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNClassificationSQL, "", kb, class2, []any{kb, kb}))
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNClassificationSQL, "", kb, class2, []any{kb, "kb-2"}))

	// Denied: document-denied 4 args bound to kb/doc/kb.
	docDenied := "SELECT\n EXISTS(SELECT 1 FROM feishu_legacy_resources\n WHERE knowledge_base_id=? AND knowledge_id=? AND state IN ('hold','revoked'))\n OR EXISTS(SELECT 1 FROM data_sources d JOIN knowledges k ON k.metadata->>'datasource_id'=d.id\n WHERE k.id=? AND d.knowledge_base_id=? AND d.deleted_at IS NULL AND d.legacy_access_state='revoked')"
	require.True(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNDeniedSQL, "doc-1", kb, docDenied, []any{kb, "doc-1", "doc-1", kb}))
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNDeniedSQL, "doc-1", kb, docDenied, []any{kb, "doc-2", "doc-1", kb}))

	// Any other SQL on a released read kind refuses.
	require.False(t, CheckNativeEnabledReleasedReadSQL(ctx, root, tok, NativeWikiNamespaceNLocalSQL, "", kb, "SELECT 1", []any{kb}))
}

func mustAssetPredicate(t *testing.T, root *gorm.DB) string {
	t.Helper()
	// With guard flags not installed, AssetSourceReadPredicate returns "1=1".
	p, err := AssetSourceReadPredicate(root, "asset_source")
	require.NoError(t, err)
	return p.SQL
}

// H4: legitimate >8 KB unions must produce exact placeholder parity up to 4096,
// and 4096/4097 boundaries refuse/allow before any driver call.
func TestNativeEnabledReleasedScalarManyKBs(t *testing.T) {
	head := `SELECT EXISTS(SELECT 1 FROM (
 SELECT knowledge_base_id FROM feishu_legacy_resources
 UNION SELECT knowledge_base_id FROM data_sources WHERE type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'
 ) s LEFT JOIN knowledge_bases k ON k.id=s.knowledge_base_id LEFT JOIN tenants t ON t.id=k.tenant_id
 WHERE s.knowledge_base_id IN (`
	tail := `) AND (k.id IS NULL OR k.deleted_at IS NOT NULL OR t.id IS NULL OR t.status<>'active' OR t.deleted_at IS NOT NULL))`
	ids := make([]string, 10)
	args := make([]any, 10)
	for i := range ids {
		ids[i] = "kb-" + strconv.Itoa(i)
		args[i] = ids[i]
	}
	tok := buildReleasedTokenForTest(ids...)
	sql := head + "?,?,?,?,?,?,?,?,?,?" + tail
	require.True(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedInvalid, "", "", sql, args), "10 KB union must be accepted")

	// 4096 KB union allowed at boundary.
	big := make([]string, 4096)
	bigArgs := make([]any, 4096)
	for i := range big {
		big[i] = "kb-" + strconv.Itoa(i)
		bigArgs[i] = big[i]
	}
	bigTok := buildReleasedTokenForTest(big...)
	// Build exact placeholder string without going through huge literal.
	var b strings.Builder
	for i := 0; i < 4096; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}
	require.True(t, CheckNativeEnabledReleasedScalar(bigTok, NativeWikiNamespaceD1ReleasedInvalid, "", "", head+b.String()+tail, bigArgs), "4096 KB union allowed")

	// 4097 KB union refused before allocation.
	over := make([]string, 4097)
	for i := range over {
		over[i] = "kb-" + strconv.Itoa(i)
	}
	overTok := buildReleasedTokenForTest(over...)
	_, ok := releasedExpectedKBs(overTok)
	require.False(t, ok, "4097 KB union refused")
}

// A copied token pointer carried in a different context must not match: the
// token identity is pointer-based and bound to the exact frame context.
func TestNativeEnabledReleasedTokenBinding(t *testing.T) {
	ctxA := WithLegacyReadScope(context.Background())
	ctxB := WithLegacyReadScope(context.Background())
	scopeA := ctxA.Value(legacyReadScopeContextKey).(*legacyReadScope)
	tok := &NativeEnabledReleasedToken{binding: &NativeDefaultLegacyObservationBinding{original: scopeA}, scratch: scopeA, frameCtx: ctxA}
	tok.self = tok
	require.True(t, NativeEnabledReleasedTokenMatches(tok, tok.binding, ctxA))
	require.False(t, NativeEnabledReleasedTokenMatches(tok, tok.binding, ctxB), "different frame context refuses")
	require.False(t, NativeEnabledReleasedTokenMatches(nil, tok.binding, ctxA))
	require.False(t, NativeEnabledReleasedTokenMatches(tok, &NativeDefaultLegacyObservationBinding{original: scopeA}, ctxA), "different binding refuses")
	// A copied token object is not the same pointer.
	copied := *tok
	require.False(t, NativeEnabledReleasedTokenMatches(&copied, tok.binding, ctxA), "copied token is not the sealed token")
}
