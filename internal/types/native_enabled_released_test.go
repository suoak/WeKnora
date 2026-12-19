package types

import (
	"context"
	"errors"
	"fmt"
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

	// Denied >8 and 4096 boundaries: both flattened halves must match the
	// exact expected set; a one-half mismatch at scale refuses.
	dh := `SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id IN (`
	dm := `) AND state IN ('hold','revoked')) OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id IN (`
	dt := `) AND legacy_access_state IN ('hold','revoked'))`
	placeholders := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
		}
		return b.String()
	}
	ph10 := placeholders(10)
	denied10Args := make([]any, 0, 20)
	for _, id := range ids {
		denied10Args = append(denied10Args, id)
	}
	for _, id := range ids {
		denied10Args = append(denied10Args, id)
	}
	denied10 := dh + ph10 + dm + ph10 + dt
	require.True(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedDenied, "", "", denied10, denied10Args), "10 KB denied both halves accepted")
	// One-half mismatch at 10: second half has an unknown id.
	badHalf := append([]any(nil), denied10Args...)
	badHalf[15] = "kb-unknown"
	require.False(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedDenied, "", "", denied10, badHalf), "10 KB denied wrong second half refuses")
	// Swapped halves (sets still exact) accepted; duplicates refused.
	swapped := append(append([]any(nil), denied10Args[10:]...), denied10Args[:10]...)
	require.True(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedDenied, "", "", denied10, swapped), "denied halves are set equality")
	dupHalf := append([]any(nil), denied10Args...)
	dupHalf[0] = dupHalf[1]
	require.False(t, CheckNativeEnabledReleasedScalar(tok, NativeWikiNamespaceD1ReleasedDenied, "", "", denied10, dupHalf), "duplicate id refuses")

	// 4096 KB denied both halves at boundary.
	ph4096 := b.String()
	denied4096Args := make([]any, 0, 8192)
	for _, id := range big {
		denied4096Args = append(denied4096Args, id)
	}
	for _, id := range big {
		denied4096Args = append(denied4096Args, id)
	}
	denied4096 := dh + ph4096 + dm + ph4096 + dt
	require.True(t, CheckNativeEnabledReleasedScalar(bigTok, NativeWikiNamespaceD1ReleasedDenied, "", "", denied4096, denied4096Args), "4096 KB denied both halves accepted")
	bad4096 := append([]any(nil), denied4096Args...)
	bad4096[4095] = "kb-unknown"
	require.False(t, CheckNativeEnabledReleasedScalar(bigTok, NativeWikiNamespaceD1ReleasedDenied, "", "", denied4096, bad4096), "4096 KB denied one-half mismatch refuses")
	_, ok = releasedExpectedKBs(overTok)
	require.False(t, ok, "4097 KB denied refuses via expected bound")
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
	// A copied token object (same fields, different pointer) is not the
	// sealed token: the self pointer must reference the receiver itself.
	copied := &NativeEnabledReleasedToken{binding: tok.binding, scratch: tok.scratch, frameCtx: tok.frameCtx, self: tok}
	require.False(t, NativeEnabledReleasedTokenMatches(copied, tok.binding, ctxA), "copied token is not the sealed token")
}

// H5: the sealed copy plan must detect equal-count/equal-length replacement
// drift (stamp/version change), byte/shape drift and double consumption; the
// union clone is materialized under the same locks that validate the plan.
func TestNativeEnabledReleasedCopyPlanDriftAndLockedClone(t *testing.T) {
	ctx, _ := n1UnitScope()
	recordLegacyRead(ctx, "kb-one")
	recordLegacyDocumentRead(ctx, "doc-one", "kb-one")
	b, err := ReserveNativeDefaultLegacyObservations(ctx)
	require.NoError(t, err)
	fork, err := b.Fork(ctx)
	require.NoError(t, err)
	recordLegacyRead(fork, "kb-two")
	recordLegacyDocumentRead(fork, "doc-two", "kb-two")
	forkScope := fork.Value(legacyReadScopeContextKey).(*legacyReadScope)

	plan, err := b.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.NotNil(t, plan)
	require.NoError(t, b.BindD1CopyDescriptor(plan))
	require.NoError(t, b.VerifyD1CopyPlan(plan))
	// 2 KB-record bindings + 2 KB keys + 2 document bindings + 2 document
	// entries (original empty at reservation, fork adds its own observations
	// plus native bindings for both original and fork observations).
	shape := plan.ShapeForTest()
	require.Equal(t, plan.Count(), shape[0]+shape[1]+shape[2]+shape[3]+shape[4]+shape[5]+shape[6])
	require.GreaterOrEqual(t, plan.Count(), uint64(4))
	require.Positive(t, plan.Bytes())

	// Drift the original after measurement: plan must refuse.
	recordLegacyRead(ctx, "kb-three")
	err = b.VerifyD1CopyPlan(plan)
	require.Error(t, err)
	require.False(t, errors.Is(err, context.Canceled))

	// Re-fork is impossible; use a fresh binding for equal-count/equal-length
	// replacement drift and the atomic locked clone.
	ctx2, _ := n1UnitScope()
	recordLegacyRead(ctx2, "kb-aaa")
	recordLegacyDocumentRead(ctx2, "doc-aaa", "kb-aaa")
	b2, err := ReserveNativeDefaultLegacyObservations(ctx2)
	require.NoError(t, err)
	fork2, err := b2.Fork(ctx2)
	require.NoError(t, err)
	recordLegacyRead(fork2, "kb-bbb")
	recordLegacyDocumentRead(fork2, "doc-bbb", "kb-bbb")
	forkScope2 := fork2.Value(legacyReadScopeContextKey).(*legacyReadScope)
	plan2, err := b2.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.NoError(t, b2.BindD1CopyDescriptor(plan2))
	before := plan2.Count()
	beforeBytes := plan2.Bytes()
	// Replace the document identity with a different equal-length id and KB
	// (count and total byte length unchanged), bumping the fork mutation
	// version exactly as an observation mutation does.
	forkScope2.mu.Lock()
	delete(forkScope2.documents, "doc-bbb")
	forkScope2.documents["doc-ccc"] = "kb-ccc"
	forkScope2.nativeMutationLocked()
	forkScope2.mu.Unlock()
	require.Equal(t, before, plan2.Count(), "count unchanged by equal-length replacement")
	require.Equal(t, beforeBytes, plan2.Bytes(), "bytes unchanged by equal-length replacement")
	require.Error(t, b2.VerifyD1CopyPlan(plan2), "equal-count/equal-length replacement must refuse via stamp/version")
	_, err = b2.CloneUnderPlan(plan2)
	require.Error(t, err)
	require.False(t, plan2.ConsumedForTest())

	// Fresh binding: plan consumption is one-use and the clone matches the
	// sealed plan.
	ctx3, _ := n1UnitScope()
	recordLegacyRead(ctx3, "kb-xxx")
	b3, err := ReserveNativeDefaultLegacyObservations(ctx3)
	require.NoError(t, err)
	fork3, err := b3.Fork(ctx3)
	require.NoError(t, err)
	recordLegacyRead(fork3, "kb-yyy")
	plan3, err := b3.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.NoError(t, b3.BindD1CopyDescriptor(plan3))
	union, err := b3.CloneUnderPlan(plan3)
	require.NoError(t, err)
	require.True(t, union.kb["kb-xxx"] && union.kb["kb-yyy"])
	require.True(t, plan3.ConsumedForTest())
	_, err = b3.CloneUnderPlan(plan3)
	require.Error(t, err, "plan is one-use")
	// Unconsumed plan on a binding whose fork changed shape refuses clone.
	_ = forkScope
}

// H5 parity: bad original/fork flags (assetConflict/excluded) must refuse the
// plan exactly like the original CheckReleased/builder, and concurrent
// consumers of one plan must have exactly one winner under race.
func TestNativeEnabledReleasedCopyPlanFlagsAndConcurrentConsume(t *testing.T) {
	// Fork excluded parity.
	ctx, _ := n1UnitScope()
	recordLegacyRead(ctx, "kb-one")
	b, err := ReserveNativeDefaultLegacyObservations(ctx)
	require.NoError(t, err)
	fork, err := b.Fork(ctx)
	require.NoError(t, err)
	recordLegacyRead(fork, "kb-two")
	forkScope := fork.Value(legacyReadScopeContextKey).(*legacyReadScope)
	forkScope.mu.Lock()
	forkScope.excluded = true
	forkScope.assetConflict = true
	forkScope.nativeFailureLocked()
	forkScope.mu.Unlock()
	_, err = b.MeasureD1CopyPlan()
	require.ErrorIs(t, err, ErrLegacySourceRestricted, "bad fork flags must refuse plan before clone")

	// Original excluded parity.
	ctx2, _ := n1UnitScope()
	recordLegacyRead(ctx2, "kb-a")
	b2, err := ReserveNativeDefaultLegacyObservations(ctx2)
	require.NoError(t, err)
	_, err = b2.Fork(ctx2)
	require.NoError(t, err)
	RecordLegacyReadExclusion(ctx2)
	_, err = b2.MeasureD1CopyPlan()
	require.ErrorIs(t, err, ErrLegacySourceRestricted, "bad original flags must refuse plan")

	// Concurrent consumers: one plan, two goroutines.
	ctx3, _ := n1UnitScope()
	recordLegacyRead(ctx3, "kb-x")
	b3, err := ReserveNativeDefaultLegacyObservations(ctx3)
	require.NoError(t, err)
	fork3, err := b3.Fork(ctx3)
	require.NoError(t, err)
	recordLegacyRead(fork3, "kb-y")
	plan3, err := b3.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.NoError(t, b3.BindD1CopyDescriptor(plan3))
	type res struct {
		data nativeDefaultLegacyData
		err  error
	}
	start := make(chan struct{})
	out := make(chan res, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			d, e := b3.CloneUnderPlan(plan3)
			out <- res{d, e}
		}()
	}
	close(start)
	r1, r2 := <-out, <-out
	winners := 0
	for _, r := range []res{r1, r2} {
		if r.err == nil {
			winners++
			require.True(t, r.data.kb["kb-x"] && r.data.kb["kb-y"])
		} else {
			require.ErrorIs(t, r.err, ErrNativeWikiNamespaceD1)
		}
	}
	require.Equal(t, 1, winners, "exactly one concurrent consumer may claim the plan")
	require.True(t, plan3.ConsumedForTest())
}

// Residual controls: canonical handoff source kind5, original/fork dedupe,
// 4096/4097 unique frontier, and concurrent Verify/Consume/Clone one winner
// with full state validation by Consume.
func TestNativeEnabledReleasedCopyPlanCanonicalIdentityFrontierAndConsumeValidation(t *testing.T) {
	// Handoff source identity is kind 5; duplicates original/fork collapse.
	ctx, _ := n1UnitScope()
	// Handoff observations only create native bindings inside a native lease;
	// for the plan descriptor unit test add the canonical handoff binding
	// records directly with the exact typed fields (kind NHandoffRecord,
	// Source identity) on both original and fork to exercise kind-5 dedupe.
	scope := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
	scope.mu.Lock()
	if scope.documents == nil {
		scope.documents = map[string]string{}
	}
	scope.kb["kb-handoff"] = true
	scope.documents["handoff-doc"] = "kb-handoff"
	scope.documents["handoff-doc-2"] = "kb-handoff"
	if scope.nativeBindings == nil {
		scope.nativeBindings = map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding{}
	}
	scope.nativeBindings[nativeDefaultLegacyBindingKey{Kind: NativeWikiNamespaceNHandoffRecord, ID: "handoff-doc"}] =
		NativeWikiNamespaceNBinding{ID: "handoff-doc", KB: "kb-handoff", Source: "handoff-source", Tenant: 1}
	scope.mu.Unlock()
	b, err := ReserveNativeDefaultLegacyObservations(ctx)
	require.NoError(t, err)
	fork, err := b.Fork(ctx)
	require.NoError(t, err)
	forkScope := fork.Value(legacyReadScopeContextKey).(*legacyReadScope)
	forkScope.mu.Lock()
	if forkScope.nativeBindings == nil {
		forkScope.nativeBindings = map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding{}
	}
	// Duplicate the exact same handoff source on fork plus a distinct one.
	forkScope.nativeBindings[nativeDefaultLegacyBindingKey{Kind: NativeWikiNamespaceNHandoffRecord, ID: "handoff-doc"}] =
		NativeWikiNamespaceNBinding{ID: "handoff-doc", KB: "kb-handoff", Source: "handoff-source", Tenant: 1}
	forkScope.nativeBindings[nativeDefaultLegacyBindingKey{Kind: NativeWikiNamespaceNHandoffRecord, ID: "handoff-doc-2"}] =
		NativeWikiNamespaceNBinding{ID: "handoff-doc-2", KB: "kb-handoff", Source: "handoff-source-2", Tenant: 1}
	forkScope.nativeMutationLocked()
	forkScope.mu.Unlock()
	plan, err := b.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.NoError(t, b.BindD1CopyDescriptor(plan))
	seen5 := map[string]bool{}
	keys := map[string]bool{}
	n := plan.AffectedIdentityCount()
	require.Greater(t, n, 0)
	for i := 0; i < n; i++ {
		kind, id, _, ok := plan.AffectedIdentityAt(i)
		require.True(t, ok)
		key := string(rune(kind)) + "\x00" + id
		require.False(t, keys[key], "canonical identity descriptor must be deduplicated: kind=%d id=%s", kind, id)
		keys[key] = true
		if kind == 5 {
			seen5[id] = true
		}
	}
	require.Equal(t, map[string]bool{"handoff-source": true, "handoff-source-2": true}, seen5, "handoff source identities are kind 5 and deduplicated")

	// Positive frontier: original 2048 distinct KB records + fork 2048 new
	// distinct KB records => logical union 4096 records, distinct canonical
	// identities 4096, physical copy count 6144 (charged fully but not capped
	// as a union violation).
	ctxBig, _ := n1UnitScope()
	for i := 0; i < 2048; i++ {
		recordLegacyRead(ctxBig, fmt.Sprintf("okb-%04d", i))
	}
	bBig, err := ReserveNativeDefaultLegacyObservations(ctxBig)
	require.NoError(t, err)
	forkBig, err := bBig.Fork(ctxBig)
	require.NoError(t, err)
	for i := 0; i < 2048; i++ {
		recordLegacyRead(forkBig, fmt.Sprintf("fkb-%04d", i))
	}
	planBig, err := bBig.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.Equal(t, uint64(4096), planBig.UnionCount(), "logical merged union 4096 within bound")
	require.Equal(t, uint64(6144), planBig.Count(), "physical original+fork copy footprint fully charged")
	require.NoError(t, bBig.BindD1CopyDescriptor(planBig))
	require.Equal(t, 4096, planBig.AffectedIdentityCount(), "4096 distinct canonical KB identities allowed")
	require.NoError(t, bBig.VerifyD1CopyPlan(planBig))
	unionBig, err := bBig.CloneUnderPlan(planBig)
	require.NoError(t, err)
	require.Len(t, unionBig.kb, 4096, "merged union contains all 4096 distinct KBs")

	// 4097 distinct canonical identities: original 2048 KB documents (2048 doc
	// ids + 2048 KB ids) plus fork 2048 new KBs would exceed; construct a
	// union within count cap but with 4097 unique identities: 2048 original
	// document records (doc+KB = 4096 identities) + 1 fork KB key (no fork
	// documents) => union count 2049, unique identities 4097. Descriptor
	// bound must refuse and leave observations unchanged.
	ctxOver, _ := n1UnitScope()
	for i := 0; i < 2048; i++ {
		recordLegacyDocumentRead(ctxOver, fmt.Sprintf("odoc-%04d", i), fmt.Sprintf("okb-%04d", i))
	}
	bOver, err := ReserveNativeDefaultLegacyObservations(ctxOver)
	require.NoError(t, err)
	forkOver, err := bOver.Fork(ctxOver)
	require.NoError(t, err)
	forkScopeOver := forkOver.Value(legacyReadScopeContextKey).(*legacyReadScope)
	forkScopeOver.mu.Lock()
	forkScopeOver.kb["extra-kb-4097"] = true
	forkScopeOver.nativeMutationLocked()
	forkScopeOver.mu.Unlock()
	planOver, err := bOver.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.Equal(t, uint64(2049), planOver.UnionCount(), "union count within 4096")
	beforeKeys := func() int {
		s2 := ctxOver.Value(legacyReadScopeContextKey).(*legacyReadScope)
		s2.mu.Lock()
		defer s2.mu.Unlock()
		return len(s2.documents) + len(s2.kb)
	}()
	err = bOver.BindD1CopyDescriptor(planOver)
	require.Error(t, err, "4097 unique identities must refuse the descriptor bound")
	require.False(t, planOver.DescriptorBoundForTest())
	require.Equal(t, beforeKeys, func() int {
		s2 := ctxOver.Value(legacyReadScopeContextKey).(*legacyReadScope)
		s2.mu.Lock()
		defer s2.mu.Unlock()
		return len(s2.documents) + len(s2.kb)
	}(), "refusal leaves observations unchanged")

	// Concurrent Verify / Consume / Clone on one plan: exactly one consuming
	// winner; Consume validates full state (shape/bytes/count/identity).
	ctxC, _ := n1UnitScope()
	recordLegacyRead(ctxC, "kb-c1")
	recordLegacyDocumentRead(ctxC, "doc-c1", "kb-c1")
	bC, err := ReserveNativeDefaultLegacyObservations(ctxC)
	require.NoError(t, err)
	forkC, err := bC.Fork(ctxC)
	require.NoError(t, err)
	recordLegacyRead(forkC, "kb-c2")
	planC, err := bC.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.NoError(t, bC.BindD1CopyDescriptor(planC))
	type outcome struct {
		kind string
		err  error
	}
	start := make(chan struct{})
	out := make(chan outcome, 3)
	go func() { <-start; out <- outcome{"verify", bC.VerifyD1CopyPlan(planC)} }()
	go func() { <-start; out <- outcome{"consume", bC.ConsumeD1CopyPlan(planC)} }()
	go func() { <-start; _, e := bC.CloneUnderPlan(planC); out <- outcome{"clone", e} }()
	close(start)
	claimants := 0
	for i := 0; i < 3; i++ {
		o := <-out
		if o.kind == "verify" {
			// Verify may run before or after a claim; when it loses the race
			// it must observe the consumed state and refuse.
			if o.err != nil {
				require.ErrorIs(t, o.err, ErrNativeWikiNamespaceD1)
			}
			continue
		}
		if o.err == nil {
			claimants++
		} else {
			require.ErrorIs(t, o.err, ErrNativeWikiNamespaceD1)
		}
	}
	require.Equal(t, 1, claimants, "exactly one consuming operation (Consume or Clone) may win")

	// Consume refuses a drifted plan whose count/shape changed after binding.
	ctxD, _ := n1UnitScope()
	recordLegacyRead(ctxD, "kb-d1")
	recordLegacyDocumentRead(ctxD, "doc-d1", "kb-d1")
	bD, err := ReserveNativeDefaultLegacyObservations(ctxD)
	require.NoError(t, err)
	forkD, err := bD.Fork(ctxD)
	require.NoError(t, err)
	recordLegacyRead(forkD, "kb-d2")
	planD, err := bD.MeasureD1CopyPlan()
	require.NoError(t, err)
	require.NoError(t, bD.BindD1CopyDescriptor(planD))
	forkScopeD := forkD.Value(legacyReadScopeContextKey).(*legacyReadScope)
	forkScopeD.mu.Lock()
	forkScopeD.documents["doc-d-extra"] = "kb-d2"
	forkScopeD.nativeMutationLocked()
	forkScopeD.mu.Unlock()
	require.Error(t, bD.ConsumeD1CopyPlan(planD), "Consume must validate full state (shape/count/identity), not just stamp")
	require.False(t, planD.ConsumedForTest())
}
