package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type pageEpochProcessResult struct {
	Epoch        string `json:"epoch"`
	PlanEpoch    string `json:"plan_epoch"`
	Source       string `json:"source"`
	Activated    bool   `json:"activated"`
	InputChanged bool   `json:"input_changed"`
	Resumable    bool   `json:"resumable"`
}

func TestWikiSinglePageEpochAcrossProcessTimezones(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" {
		t.Skip("requires isolated PostgreSQL and independent process time zones")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	f := prepareWikiSelectionFixture(t)
	repo := repository.NewWikiPageRepository(f.DB)
	initial := checkpointSourceContext(t, repo)
	page := &types.WikiPage{
		ID: "page-epoch-zone-test", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "entity/zone-subject",
		Title: "Synthetic subject", Content: "UNPROVED historical text", PageType: "entity", Status: "published",
		Version: 1, LastEditSource: types.WikiEditSourcePipeline, SourceRefs: types.StringArray{"public-two-doc"},
	}
	require.NoError(t, repo.Create(initial, page))
	require.NoError(t, f.DB.Where("page_id=?", page.ID).Delete(&repository.WikiMCPProvenance{}).Error)
	dsn := f.DB.Dialector.(*postgres.Dialector).DSN
	binary, err := os.Executable()
	require.NoError(t, err)
	child := func(zone, plan string) pageEpochProcessResult {
		t.Helper()
		command := exec.Command(binary, "-test.run=^TestWikiSinglePageEpochProcessChild$")
		command.Env = append(os.Environ(), "TZ="+zone, "WIKI_PAGE_EPOCH_TEST_DSN="+dsn,
			"WIKI_PAGE_EPOCH_TEST_PLAN="+plan)
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		var result pageEpochProcessResult
		found := false
		for _, line := range strings.Split(string(output), "\n") {
			if strings.HasPrefix(line, "PAGE_EPOCH_RESULT:") {
				require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "PAGE_EPOCH_RESULT:")), &result))
				found = true
			}
		}
		require.True(t, found, "child must return metadata only")
		return result
	}
	utc := child("UTC", "")
	cst := child("Asia/Shanghai", "")
	require.NotEqual(t, utc.Epoch, cst.Epoch, "reproduce the original process-local canonical representation")
	require.Equal(t, utc.Source, cst.Source, "actual source input has not changed")
	require.Equal(t, utc.PlanEpoch, cst.PlanEpoch, "page plans normalize instants across processes")
	require.Equal(t, utc.Epoch, utc.PlanEpoch, "legacy UTC plans retain the identical full metadata fence")
	preview, err := repository.PrepareWikiSinglePageRefresh(context.Background(), f.DB, 1, "public-two",
		"public-two-doc", page.ID, 1, "", false)
	require.NoError(t, err)
	admitted, err := repository.PrepareWikiSinglePageRefresh(context.Background(), f.DB, 1, "public-two",
		"public-two-doc", page.ID, 1, preview.Snapshot, true)
	require.NoError(t, err)
	activated := child("Asia/Shanghai", admitted.Plan.PlanID)
	require.True(t, activated.Activated,
		"an unchanged UTC plan must activate in the CST worker without a new operation")
	require.True(t, activated.Resumable, "continuation retains the original plan and operation")
	var calls int64
	require.NoError(t, f.DB.Table("physical_model_calls").Count(&calls).Error)
	require.Zero(t, calls, "activation never sends a model request")
	require.NoError(t, f.DB.Exec("UPDATE chunks SET content='a real new revision' WHERE knowledge_id=?",
		"public-two-doc").Error)
	changed := child("Asia/Shanghai", admitted.Plan.PlanID)
	require.False(t, changed.Activated)
	require.True(t, changed.InputChanged, "raw content changes still invalidate the original plan")
}

func TestWikiSinglePageEpochProcessChild(t *testing.T) {
	dsn := os.Getenv("WIKI_PAGE_EPOCH_TEST_DSN")
	if dsn == "" {
		t.Skip("only the isolated timezone parent starts this child")
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	parent, err := url.Parse(os.Getenv("FEISHU_LEGACY_TEST_DSN"))
	require.NoError(t, err)
	require.NotEmpty(t, parent.Hostname())
	require.Equal(t, parent.Hostname(), u.Hostname())
	require.Equal(t, parent.Port(), u.Port())
	require.Equal(t, "true", os.Getenv("WIKI_SELECTION_NATIVE_TEST"))
	require.True(t, strings.HasPrefix(u.Path, "/feishu_atomic_test_"))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	audit, err := repository.AuditWikiRecovery(ctx, db, 1, "public-two")
	require.NoError(t, err)
	result := pageEpochProcessResult{
		Epoch: audit.SourceEpochs["public-two-doc"], Source: audit.SourceVersion["public-two-doc"],
	}
	plan := os.Getenv("WIKI_PAGE_EPOCH_TEST_PLAN")
	if plan == "" {
		preview, err := repository.PrepareWikiSinglePageRefresh(ctx, db, 1, "public-two", "public-two-doc",
			"page-epoch-zone-test", 1, "", false)
		require.NoError(t, err)
		result.PlanEpoch = preview.Target.SourceEpoch
	} else {
		repo := repository.NewWikiPageRepository(db)
		work, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
		require.NoError(t, err)
		var row types.TaskPendingOp
		require.NoError(t, db.Where("scope='wiki_source_recovery_plan' AND dedup_key=?", plan).Take(&row).Error)
		var stored repository.WikiSourceRecoveryPlan
		require.NoError(t, json.Unmarshal(row.Payload, &stored))
		resumed, resumeErr := repository.InspectWikiSinglePageRefreshResume(ctx, db, 1, "public-two",
			"public-two-doc", "page-epoch-zone-test", plan)
		result.Resumable = resumeErr == nil && resumed.Plan.OperationID == stored.OperationID &&
			resumed.Plan.PlanID == stored.PlanID && resumed.MaxModelCalls == stored.MaxModelCalls
		_, err = repository.ActivateWikiSourceRecovery(work, repo, plan, "public-two-doc", stored.OperationID)
		result.Activated = err == nil
		result.InputChanged = errors.Is(err, repository.ErrWikiMCPInputsChanged)
	}
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	fmt.Printf("PAGE_EPOCH_RESULT:%s\n", encoded)
}
