package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOrdinaryUploadParserFailureRetriesKeepTheBoundEpoch(t *testing.T) {
	db, middleware, task := ordinaryTaskReadFixture(t)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	_, attempt, err := tracker.OpenAttempt(context.Background(), "upload", "")
	require.NoError(t, err)
	require.Equal(t, 1, attempt)
	repo := repository.NewKnowledgeRepository(db)
	svc := &knowledgeService{repo: repo, spanTracker: tracker}
	for retry := 0; retry <= 3; retry++ {
		base := types.WithTaskRetryMetadata(types.WithLegacyReadScope(context.Background()), retry, 3)
		err := middleware.WrapPrivateTaskHandler(func(ctx context.Context, delivery *asynq.Task) error {
			var payload types.DocumentProcessPayload
			require.NoError(t, json.Unmarshal(delivery.Payload(), &payload))
			require.Equal(t, attempt, payload.Attempt)
			ctx, err = access.WithKBTaskWrite(ctx, &types.KnowledgeBase{ID: "public-kb", TenantID: 99}, 99)
			require.NoError(t, err)
			ctx = withAttempt(ctx, payload.Attempt)
			row, err := repo.GetKnowledgeByID(ctx, 99, "upload")
			require.NoError(t, err)
			svc.beginStage(ctx, row.ID, types.StageDocReader, nil)
			cause := errors.New("PDF parser: malformed document")
			svc.failStage(ctx, row.ID, types.StageDocReader, "DOCREADER_PARSE_FAILED", cause.Error(), cause)
			_, failure := svc.recordKnowledgeParseFailure(ctx, row, cause, retry == 3)
			return failure
		})(base, task)
		require.ErrorContains(t, err, "malformed document")
		require.Equal(t, attempt, tracker.LatestAttempt(context.Background(), "upload"))
		var stored struct{ ParseStatus, ErrorMessage string }
		err = db.Raw("SELECT parse_status,error_message FROM knowledges WHERE id='upload'").Scan(&stored).Error
		require.NoError(t, err)
		require.NotEmpty(t, stored.ErrorMessage)
		if retry < 3 {
			require.Equal(t, types.ParseStatusProcessing, stored.ParseStatus)
		} else {
			require.Equal(t, types.ParseStatusFailed, stored.ParseStatus)
		}
	}
}

func TestOrdinaryTaskFinalizingHandoffDoesNotReadProtectedParentBody(t *testing.T) {
	db, service, original := ordinaryTaskReadFixture(t)
	require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='processing' WHERE id='upload'").Error)
	seeder := repository.NewTaskPendingOpsRepository(db).(interfaces.TaskPendingOpsFinalizingSeeder)
	newOp := func() *types.TaskPendingOp {
		return &types.TaskPendingOp{
			TenantID: 99, TaskType: types.TypeWikiIngest,
			Scope: types.TaskScopeKnowledgeBase, ScopeID: "public-kb", Op: "ingest", DedupKey: "upload",
		}
	}
	base := types.WithLegacyReadScope(context.Background())
	promoted, err := seeder.SeedKnowledgeFinalizingWithPendingOp(base, "upload", 1, newOp())
	require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
	require.False(t, promoted)
	task := asynq.NewTask(types.TypeKnowledgePostProcess, original.Payload())
	err = service.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
		promoted, err := seeder.SeedKnowledgeFinalizingWithPendingOp(ctx, "held-source", 1, newOp())
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted, "parent metadata scope cannot target a sibling")
		require.False(t, promoted)
		promoted, err = seeder.SeedKnowledgeFinalizingWithPendingOp(ctx, "upload", 1, newOp())
		require.NoError(t, err)
		require.True(t, promoted)
		promoted, err = seeder.SeedKnowledgeFinalizingWithPendingOp(ctx, "upload", 1, newOp())
		require.NoError(t, err)
		require.False(t, promoted, "duplicate delivery cannot allocate another slot")
		var parent types.KnowledgeBase
		require.ErrorIs(t, db.WithContext(ctx).First(&parent, "id=?", "public-kb").Error,
			types.ErrLegacySourceRestricted)
		_, err = repository.NewKnowledgeRepository(db).GetKnowledgeByID(ctx, 99, "held-source")
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
		return nil
	})(base, task)
	require.NoError(t, err)
	var row struct {
		ParseStatus          string
		PendingSubtasksCount int
	}
	require.NoError(
		t,
		db.Raw("SELECT parse_status,pending_subtasks_count FROM knowledges WHERE id='upload'").Scan(&row).Error,
	)
	require.Equal(t, types.ParseStatusFinalizing, row.ParseStatus)
	require.Equal(t, 1, row.PendingSubtasksCount)
	var count int64
	require.NoError(t, db.Table("task_pending_ops").Where("dedup_key='upload'").Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func ordinaryTaskReadFixture(t *testing.T) (*gorm.DB, *FeishuPersonalService, *asynq.Task) {
	t.Helper()
	f := fixture.New(t)
	db := f.DB
	require.NoError(t, db.Create(&types.Knowledge{
		ID: "upload", TenantID: 99, KnowledgeBaseID: "public-kb", Channel: "web", Type: "file",
		FilePath: "ordinary-upload", FileHash: "ordinary-hash", ParseStatus: "pending", Metadata: types.JSON(`{}`),
	}).Error)
	require.NoError(t, db.Create(&types.Knowledge{
		ID: "held-source", TenantID: 99, KnowledgeBaseID: "public-kb", Channel: "feishu", Type: "file",
		FilePath: "restricted-original", ParseStatus: "completed", Metadata: types.JSON(`{}`),
	}).Error)
	require.NoError(t, db.Create(&types.DataSource{
		ID: "source", TenantID: 99, KnowledgeBaseID: "public-kb", Type: "feishu", Status: "error",
		LegacyAccessState: "active", Config: types.JSON(`{}`),
	}).Error)
	require.NoError(t, db.Create(&types.FeishuLegacyResource{
		ID: "held-resource", TenantID: 99, KnowledgeBaseID: "public-kb", DataSourceID: "source",
		KnowledgeID: "held-source", ExternalID: "held-external", State: "hold",
		QuarantineSnapshot: json.RawMessage(`{}`),
	}).Error)
	require.NoError(t, db.Exec("UPDATE knowledge_bases SET description=? WHERE id=?",
		"RESTRICTED_KB_PROFILE", "public-kb").Error)
	db = types.EnableLegacyReadGuards(types.EnablePrivateKBGuards(db))
	body, err := json.Marshal(types.DocumentProcessPayload{
		TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload", FilePath: "ordinary-upload", Attempt: 1,
	})
	require.NoError(t, err)
	return db, &FeishuPersonalService{db: db}, asynq.NewTask(types.TypeDocumentProcess, body)
}

func TestOrdinaryTaskReadIsIndependentOfSiblingHoldAndNeverGrantsKBBody(t *testing.T) {
	db, s, task := ordinaryTaskReadFixture(t)
	repo := repository.NewKnowledgeRepository(db)
	_, err := repo.GetKnowledgeByID(context.Background(), 99, "upload")
	require.ErrorIs(t, err, types.ErrLegacySourceRestricted, "the original unscoped worker is blocked")
	base := types.WithLegacyReadScope(context.Background())
	err = s.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
		row, err := repo.GetKnowledgeByID(ctx, 99, "upload")
		require.NoError(t, err)
		require.Equal(t, "upload", row.ID)
		require.Equal(t, types.CallerFromContext(base), types.CallerFromContext(ctx), "no human or admin is invented")
		_, err = repo.GetKnowledgeByID(ctx, 99, "held-source")
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
		_, err = repo.GetKnowledgeByID(ctx, 99, "public-doc")
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted, "the task cannot read a sibling")
		kb, err := repository.NewKnowledgeBaseRepository(db).GetKnowledgeBaseByID(ctx, "public-kb")
		require.NoError(t, err)
		require.Equal(t, "public-kb", kb.ID)
		require.EqualValues(t, 99, kb.TenantID)
		require.Empty(t, kb.Description)
		require.Nil(t, kb.GeneratedProfile)
		var full types.KnowledgeBase
		require.ErrorIs(t, db.WithContext(ctx).First(&full, "id=?", "public-kb").Error,
			types.ErrLegacySourceRestricted, "only the repository configuration projection is allowed")
		require.NoError(t, types.CheckLegacyReadScope(db.WithContext(ctx)), "model inputs recheck this document only")
		return nil
	})(base, task)
	require.NoError(t, err)
	_, err = repo.GetKnowledgeByID(base, 99, "upload")
	require.ErrorIs(t, err, types.ErrLegacySourceRestricted, "the capability does not escape the worker")
}

func TestOrdinaryTaskReadRevalidatesSourceReplacementAndProtection(t *testing.T) {
	for _, scenario := range []string{
		"file", "channel", "metadata", "legacy", "personal", "receipt", "private", "tenant", "deleted",
	} {
		t.Run(scenario, func(t *testing.T) {
			db, s, task := ordinaryTaskReadFixture(t)
			err := s.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
				repo := repository.NewKnowledgeRepository(db)
				_, err := repo.GetKnowledgeByID(ctx, 99, "upload")
				require.NoError(t, err)
				switch scenario {
				case "file":
					require.NoError(t, db.Exec("UPDATE knowledges SET file_path='replacement' WHERE id='upload'").Error)
				case "channel":
					require.NoError(
						t,
						db.Exec("UPDATE knowledges SET channel='feishu_personal' WHERE id='upload'").Error,
					)
				case "metadata":
					require.NoError(t, db.Exec("UPDATE knowledges SET metadata=? WHERE id='upload'",
						`{"datasource_id":"source"}`).Error)
				case "legacy":
					require.NoError(t, db.Create(&types.FeishuLegacyResource{
						ID: "new-binding", TenantID: 99, KnowledgeBaseID: "public-kb", DataSourceID: "source",
						KnowledgeID: "upload", ExternalID: "new-external", State: "active",
						QuarantineSnapshot: json.RawMessage(`{}`),
					}).Error)
				case "personal":
					require.NoError(t, db.Create(&types.FeishuPersonalResource{
						ImportID: "new-personal", LogicalKnowledgeID: "upload",
					}).Error)
				case "receipt":
					require.NoError(t, db.Create(&types.TaskPendingOp{
						TenantID: 99, Scope: types.PersonalExactReceiptScope, ScopeID: "upload", Op: "staging",
						Payload: json.RawMessage(`{}`),
					}).Error)
				case "private":
					require.NoError(
						t,
						db.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-kb','A')").Error,
					)
				case "tenant":
					require.NoError(t, db.Exec("UPDATE tenants SET status='inactive' WHERE id=99").Error)
				case "deleted":
					require.NoError(
						t,
						db.Exec("UPDATE knowledge_bases SET deleted_at=CURRENT_TIMESTAMP WHERE id='public-kb'").Error,
					)
				}
				_, err = repo.GetKnowledgeByID(ctx, 99, "upload")
				require.Error(t, err, "an old context must not retain authority after a live binding changes")
				_, err = repository.NewKnowledgeBaseRepository(db).GetKnowledgeBaseByID(ctx, "public-kb")
				require.Error(t, err)
				return nil
			})(types.WithLegacyReadScope(context.Background()), task)
			require.NoError(t, err)
		})
	}
}

func TestOrdinaryTaskReadAllowsDerivedImageProgressButRejectsNewParseEpoch(t *testing.T) {
	db, s, task := ordinaryTaskReadFixture(t)
	addAttempt := func(attempt int) {
		require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
			KnowledgeID: "upload", Attempt: attempt, SpanID: "parse-epoch", Name: "parse",
			Kind: "stage", Status: "running",
		}).Error)
	}
	var first context.Context
	err := s.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
		first = ctx
		repo := repository.NewKnowledgeRepository(db)
		addAttempt(1)
		require.NoError(t, db.Exec("UPDATE knowledges SET file_hash='derived-image-progress' WHERE id='upload'").Error)
		_, err := repo.GetKnowledgeByID(ctx, 99, "upload")
		require.NoError(t, err, "image annotations do not replace the immutable original")
		addAttempt(2)
		_, err = repo.GetKnowledgeByID(ctx, 99, "upload")
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted, "reparse invalidates the old task scope")
		return nil
	})(context.Background(), task)
	require.NoError(t, err)
	require.NotNil(t, first)
	called := false
	err = s.WrapPrivateTaskHandler(func(context.Context, *asynq.Task) error { called = true; return nil })(
		context.Background(), task,
	)
	require.ErrorIs(t, err, types.ErrLegacySourceRestricted, "a stale delivery cannot mint a new scope")
	require.ErrorIs(t, err, asynq.SkipRetry, "stale deliveries do not spend another retry budget")
	require.False(t, called)
	var payload types.DocumentProcessPayload
	require.NoError(t, json.Unmarshal(task.Payload(), &payload))
	payload.Attempt = 2
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	err = s.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
		_, err := repository.NewKnowledgeRepository(db).GetKnowledgeByID(ctx, 99, "upload")
		return err
	})(context.Background(), asynq.NewTask(task.Type(), body))
	require.NoError(t, err, "the new admitted attempt has its own bounded read scope")
}

func TestOrdinaryAPIAndManualTasksWithRevokedSibling(t *testing.T) {
	for _, channel := range []string{types.ChannelWeb, types.ChannelAPI} {
		for _, manual := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/manual=%v", channel, manual), func(t *testing.T) {
				db, middleware, task := ordinaryTaskReadFixture(t)
				require.NoError(t, db.Exec(
					"UPDATE data_sources SET legacy_access_state='revoked',"+
						"deleted_at=CURRENT_TIMESTAMP WHERE id='source'",
				).Error)
				require.NoError(t, db.Exec("UPDATE knowledges SET channel=? WHERE id='upload'", channel).Error)
				if manual {
					require.NoError(t, db.Exec(
						"UPDATE knowledges SET type='manual',source='manual',file_path='',metadata=? WHERE id='upload'",
						`{"content":"safe manual text","version":2,"format":"markdown","status":"publish"}`,
					).Error)
					body, err := json.Marshal(types.ManualProcessPayload{
						TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload",
						Content: "safe manual text", ManualVersion: 2, NeedCleanup: true,
					})
					require.NoError(t, err)
					task = asynq.NewTask(types.TypeManualProcess, body)
				}
				tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
				// ReparseKnowledge opens an attempt before enqueue; manual workers currently
				// open another. Both epochs must remain usable without weakening revision fencing.
				if manual {
					_, _, err := tracker.OpenAttempt(context.Background(), "upload", "")
					require.NoError(t, err)
				}
				for retry := 0; retry < 3; retry++ {
					err := middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
						repo := repository.NewKnowledgeRepository(db)
						row, err := repo.GetKnowledgeByID(ctx, 99, "upload")
						require.NoError(t, err)
						_, err = repo.GetKnowledgeByID(ctx, 99, "held-source")
						require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
						kb, err := repository.NewKnowledgeBaseRepository(db).GetKnowledgeBaseByID(ctx, "public-kb")
						require.NoError(t, err)
						require.Empty(t, kb.Description)
						var full types.KnowledgeBase
						require.ErrorIs(t,
							db.WithContext(ctx).First(&full, "id=?", "public-kb").Error,
							types.ErrLegacySourceRestricted)
						ctx, err = access.WithKBTaskWrite(ctx, kb, 99)
						require.NoError(t, err)
						if manual {
							_, _, err = tracker.OpenAttempt(ctx, "upload", "")
							require.NoError(t, err)
						}
						if manual {
							require.NoError(t, db.Exec(
								"UPDATE knowledges SET metadata=? WHERE id='upload'",
								`{"content":"safe manual text","version":2,"format":"markdown","status":"publish",`+
									`"process_config":{"chunk_size":512},"image_source_types":["scanned"]}`,
							).Error)
							_, err = repo.GetKnowledgeByID(ctx, 99, "upload")
							require.NoError(t, err, "derived metadata must not revoke a stable revision")
						}
						row.ParseStatus = types.ParseStatusFailed
						require.NoError(t, repo.UpdateKnowledge(ctx, row))
						if manual && retry == 2 {
							require.NoError(t, db.Exec(
								"UPDATE knowledges SET metadata=? WHERE id='upload'",
								`{"content":"replacement","version":3}`,
							).Error)
							_, err = repo.GetKnowledgeByID(ctx, 99, "upload")
							require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
						}
						return nil
					})(types.WithLegacyReadScope(context.Background()), task)
					require.NoError(t, err)
				}
				if manual {
					called := false
					err := middleware.WrapPrivateTaskHandler(
						func(context.Context, *asynq.Task) error { called = true; return nil },
					)(context.Background(), task)
					require.ErrorIs(t, err, asynq.SkipRetry)
					require.False(t, called)
				}
			})
		}
	}
}

func TestOrdinarySourceAdmissionRejectsConnectorChannelsAndMetadata(t *testing.T) {
	for _, channel := range []string{
		"feishu", "feishu_personal", "lark_drive", "im", "", types.ChannelBrowserExtension,
	} {
		require.False(t, ordinaryTaskSourceEligible(ordinaryTaskSource{
			Channel: channel, Type: "manual", Source: "manual", Metadata: types.JSON(`{}`),
		}))
	}
	for _, key := range []string{
		"datasource_id", "data_source_id", "external_id",
		"source_resource_id", "feishu_id", "lark_id",
	} {
		raw, err := json.Marshal(map[string]string{key: "connector"})
		require.NoError(t, err)
		require.False(t, ordinaryTaskSourceEligible(ordinaryTaskSource{
			Channel: types.ChannelAPI, Type: "manual", Source: "manual", Metadata: types.JSON(raw),
		}))
	}
}

func TestOrdinaryManualQueuedVersionCannotProcessSameContentNewEdit(t *testing.T) {
	db, middleware, _ := ordinaryTaskReadFixture(t)
	require.NoError(t, db.Exec(
		"UPDATE knowledges SET channel='api',type='manual',source='manual',file_path='',metadata=? WHERE id='upload'",
		`{"content":"same text","version":3}`,
	).Error)
	body, err := json.Marshal(types.ManualProcessPayload{
		TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload",
		Content: "same text", ManualVersion: 2,
	})
	require.NoError(t, err)
	called := false
	err = middleware.WrapPrivateTaskHandler(
		func(context.Context, *asynq.Task) error { called = true; return nil },
	)(context.Background(), asynq.NewTask(types.TypeManualProcess, body))
	require.ErrorIs(t, err, asynq.SkipRetry)
	require.False(t, called)
}

func TestOrdinaryManualDescendantsRequireOriginalRevision(t *testing.T) {
	for _, scenario := range []string{
		"same-content-edit", "changed-content", "draft", "missing-attempt", "unstamped-root",
	} {
		t.Run(scenario, func(t *testing.T) {
			db, middleware, _ := ordinaryTaskReadFixture(t)
			require.NoError(t, db.Exec(
				"UPDATE knowledges SET channel='api',type='manual',source='manual',file_path='',"+
					"metadata=? WHERE id='upload'",
				`{"content":"current text","version":2,"status":"publish"}`).Error)
			body, err := json.Marshal(types.ManualProcessPayload{
				TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload",
				Content: "current text", ManualVersion: 2,
			})
			require.NoError(t, err)
			tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
			attempt := 0
			err = middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
				_, attempt, err = tracker.OpenAttempt(ctx, "upload", "")
				require.NoError(t, err)
				// A context for this document cannot stamp a sibling's root.
				other, _, otherErr := tracker.OpenAttempt(ctx, "public-doc", "")
				require.NoError(t, otherErr)
				stored, otherErr := repository.NewKnowledgeSpanRepository(db).GetSpan(
					context.Background(), "public-doc", other.Attempt, other.SpanID,
				)
				require.NoError(t, otherErr)
				require.NotContains(t, stored.Metadata, ordinaryManualSpanRevision)
				return nil
			})(context.Background(), asynq.NewTask(types.TypeManualProcess, body))
			require.NoError(t, err)
			descendant := func(n int) *asynq.Task {
				payload, marshalErr := json.Marshal(types.SummaryGenerationPayload{
					TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload", Attempt: n,
				})
				require.NoError(t, marshalErr)
				return asynq.NewTask(types.TypeSummaryGeneration, payload)
			}
			err = middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
				_, readErr := repository.NewKnowledgeRepository(db).GetKnowledgeByID(ctx, 99, "upload")
				require.NoError(t, readErr)
				return nil
			})(context.Background(), descendant(attempt))
			require.NoError(t, err, "a stamped descendant of the unchanged revision remains usable")
			switch scenario {
			case "same-content-edit":
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET metadata=? WHERE id='upload'",
					`{"content":"current text","version":3,"status":"publish"}`,
				).Error)
			case "changed-content":
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET metadata=? WHERE id='upload'",
					`{"content":"replacement","version":2}`,
				).Error)
			case "draft":
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET parse_status='draft',metadata=? WHERE id='upload'",
					`{"content":"current text","version":3,"status":"draft"}`,
				).Error)
			case "missing-attempt":
				attempt = 0
			case "unstamped-root":
				_, attempt, err = tracker.OpenAttempt(context.Background(), "upload", "")
				require.NoError(t, err)
			}
			called := false
			err = middleware.WrapPrivateTaskHandler(
				func(context.Context, *asynq.Task) error { called = true; return nil },
			)(context.Background(), descendant(attempt))
			require.ErrorIs(t, err, asynq.SkipRetry)
			require.False(t, called, "old chunks cannot be processed against a newly saved revision")
		})
	}
}

func TestOrdinaryManualLegacyVersionAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, metadata string
		allow          bool
	}{
		{"first", `{"content":"same text","version":1}`, true},
		{"missing", `{"content":"same text"}`, true},
		{"zero", `{"content":"same text","version":0}`, true},
		{"later", `{"content":"same text","version":2}`, false},
		{"string-version", `{"content":"same text","version":"1"}`, false},
		{"fractional-version", `{"content":"same text","version":1.5}`, false},
		{"non-string-content", `{"content":123,"version":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, middleware, _ := ordinaryTaskReadFixture(t)
			require.NoError(t, db.Exec(
				"UPDATE knowledges SET channel='api',type='manual',source='manual',file_path='',"+
					"metadata=? WHERE id='upload'",
				tc.metadata,
			).Error)
			body, err := json.Marshal(types.ManualProcessPayload{
				TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload", Content: "same text",
			})
			require.NoError(t, err)
			called := false
			err = middleware.WrapPrivateTaskHandler(
				func(context.Context, *asynq.Task) error { called = true; return nil },
			)(context.Background(), asynq.NewTask(types.TypeManualProcess, body))
			if tc.allow {
				require.NoError(t, err)
				require.True(t, called)
			} else {
				require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
				require.False(t, called)
			}
		})
	}
}

type ordinarySummaryTaskEnqueuer struct {
	tasks []*asynq.Task
}

func (e *ordinarySummaryTaskEnqueuer) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	e.tasks = append(e.tasks, task)
	return &asynq.TaskInfo{ID: fmt.Sprint(len(e.tasks))}, nil
}

// seedOrdinaryCompletedManualFixture builds the canonical mixed-KB state: a
// completed ordinary manual document beside a revoked connector source and a
// deleted sibling, under the real legacy/private read guards.
func seedOrdinaryCompletedManualFixture(
	t *testing.T, metadata string, attempt int,
) (*gorm.DB, *FeishuPersonalService, context.Context) {
	t.Helper()
	db, middleware, _ := ordinaryTaskReadFixture(t)
	require.NoError(t, db.Exec(
		"UPDATE data_sources SET legacy_access_state='revoked',deleted_at=CURRENT_TIMESTAMP WHERE id='source'",
	).Error)
	require.NoError(t, db.Create(&types.Knowledge{
		ID: "deleted-sibling", TenantID: 99, KnowledgeBaseID: "public-kb", Channel: "web", Type: "file",
		FilePath: "deleted-sibling", ParseStatus: "completed", Metadata: types.JSON(`{}`),
	}).Error)
	require.NoError(t, db.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='deleted-sibling'").Error)
	require.NoError(t, db.Exec(
		"UPDATE knowledges SET channel='web',type='manual',source='manual',file_path='',"+
			"parse_status='completed',summary_status='completed',metadata=? WHERE id='upload'",
		metadata,
	).Error)
	if attempt > 0 {
		require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
			KnowledgeID: "upload", Attempt: attempt, SpanID: "legacy-root", Name: "knowledge_processing",
			Kind: types.SpanKindRoot, Status: types.SpanStatusDone, Metadata: types.JSONMap{},
		}).Error)
	}
	web := context.WithValue(fixture.Web("C", 99), types.TenantIDContextKey, uint64(99))
	return db, middleware, web
}

func produceOrdinaryManualRefresh(
	ctx context.Context, t *testing.T, db *gorm.DB,
) (types.SummaryGenerationPayload, *asynq.Task, error) {
	t.Helper()
	repo := repository.NewKnowledgeRepository(db)
	// The canonical revision is server-loaded through the guarded repository,
	// even though a user-facing handler would already hold it.
	knowledge, err := repo.GetKnowledgeByID(ctx, 99, "upload")
	require.NoError(t, err)
	enqueuer := &ordinarySummaryTaskEnqueuer{}
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	kbReader := repository.NewKnowledgeBaseRepository(db)
	err = enqueueSummaryRefresh(ctx, repo, enqueuer, kbReader, tracker, knowledge)
	if err != nil {
		return types.SummaryGenerationPayload{}, nil, err
	}
	require.Len(t, enqueuer.tasks, 1)
	task := enqueuer.tasks[0]
	require.Equal(t, types.TypeSummaryGeneration, task.Type())
	var payload types.SummaryGenerationPayload
	require.NoError(t, json.Unmarshal(task.Payload(), &payload))
	require.True(t, payload.Refresh)
	require.Equal(t, "upload", payload.KnowledgeID)
	require.NotContains(t, string(task.Payload()), "canonical manual body", "payload never carries document text")
	return payload, task, nil
}

func consumeOrdinaryRefresh(
	t *testing.T, db *gorm.DB, middleware *FeishuPersonalService, task *asynq.Task,
) error {
	t.Helper()
	base := types.WithLegacyReadScope(context.Background())
	return middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
		principal, hasPrincipal := types.PrincipalFromContext(ctx)
		require.False(t, hasPrincipal, "a task scope never inherits the Web principal: %#v", principal)
		require.Equal(t, types.CallerFromContext(base), types.CallerFromContext(ctx))
		repo := repository.NewKnowledgeRepository(db)
		row, err := repo.GetKnowledgeByID(ctx, 99, "upload")
		require.NoError(t, err)
		require.Equal(t, "upload", row.ID)
		_, err = repo.GetKnowledgeByID(ctx, 99, "public-doc")
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted, "sibling document stays closed")
		var full types.KnowledgeBase
		require.ErrorIs(t, db.WithContext(ctx).First(&full, "id=?", "public-kb").Error,
			types.ErrLegacySourceRestricted, "no whole-KB body grant")
		require.NoError(t, types.CheckLegacyReadScope(db.WithContext(ctx)))
		return nil
	})(base, task)
}

func TestOrdinaryManualRefreshProducerAdmitsLegacyCompletedManuals(t *testing.T) {
	for _, attempt := range []int{1, 0} {
		t.Run(fmt.Sprintf("legacy-attempt-%d", attempt), func(t *testing.T) {
			const metadata = `{"content":"canonical manual body","format":"markdown","status":"publish","version":2}`
			db, middleware, web := seedOrdinaryCompletedManualFixture(t, metadata, attempt)
			payload, task, err := produceOrdinaryManualRefresh(web, t, db)
			require.NoError(t, err)
			require.Equal(t, 2, payload.ManualVersion)
			require.Equal(t,
				fmt.Sprintf("%x", sha256.Sum256([]byte("canonical manual body"))),
				payload.ManualContentSHA256)
			require.Equal(t, attempt, payload.Attempt)
			var stored struct{ SummaryStatus string }
			require.NoError(t, db.Raw("SELECT summary_status FROM knowledges WHERE id='upload'").Scan(&stored).Error)
			require.Equal(t, types.SummaryStatusPending, stored.SummaryStatus)

			err = middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
				repo := repository.NewKnowledgeRepository(db)
				row, readErr := repo.GetKnowledgeByID(ctx, 99, "upload")
				require.NoError(t, readErr)
				require.Equal(t, "upload", row.ID)
				// A later parse attempt invalidates this exact epoch immediately.
				require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
					KnowledgeID: "upload", Attempt: attempt + 1, SpanID: fmt.Sprintf("next-%d", attempt+1),
					Name: "knowledge_processing", Kind: types.SpanKindRoot, Status: types.SpanStatusRunning,
				}).Error)
				_, readErr = repo.GetKnowledgeByID(ctx, 99, "upload")
				require.ErrorIs(t, readErr, types.ErrLegacySourceRestricted)
				return nil
			})(types.WithLegacyReadScope(context.Background()), task)
			require.NoError(t, err)
			require.Equal(t, attempt, payload.Attempt)
		})
	}
}

func TestOrdinaryManualRefreshScopeHasNoPrincipalOrKBGrant(t *testing.T) {
	for _, attempt := range []int{1, 0} {
		t.Run(fmt.Sprintf("attempt-%d", attempt), func(t *testing.T) {
			db, middleware, web := seedOrdinaryCompletedManualFixture(t,
				`{"content":"canonical manual body","version":2}`, attempt)
			_, task, err := produceOrdinaryManualRefresh(web, t, db)
			require.NoError(t, err)
			require.NoError(t, consumeOrdinaryRefresh(t, db, middleware, task))
		})
	}
}

func TestOrdinaryManualRefreshProducerRefusesNonCompletedDocuments(t *testing.T) {
	for _, status := range []string{
		types.ParseStatusPending, types.ParseStatusProcessing,
		types.ParseStatusFinalizing, types.ManualKnowledgeStatusDraft,
	} {
		t.Run(status, func(t *testing.T) {
			db, _, web := seedOrdinaryCompletedManualFixture(t,
				`{"content":"canonical manual body","version":2}`, 1)
			require.NoError(t, db.Exec("UPDATE knowledges SET parse_status=? WHERE id='upload'", status).Error)
			repo := repository.NewKnowledgeRepository(db)
			knowledge, err := repo.GetKnowledgeByID(web, 99, "upload")
			require.NoError(t, err)
			enqueuer := &ordinarySummaryTaskEnqueuer{}
			tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
			err = enqueueSummaryRefresh(
				web, repo, enqueuer, repository.NewKnowledgeBaseRepository(db), tracker, knowledge,
			)
			require.ErrorIs(t, err, ErrSummaryRefreshStale)
			require.Empty(t, enqueuer.tasks)
			var stored struct{ SummaryStatus string }
			require.NoError(t, db.Raw("SELECT summary_status FROM knowledges WHERE id='upload'").Scan(&stored).Error)
			require.Equal(t, types.SummaryStatusCompleted, stored.SummaryStatus)
		})
	}
}

func TestOrdinaryManualRefreshRejectsStaleOrForgedProof(t *testing.T) {
	const metadata = `{"content":"canonical manual body","version":2}`
	for _, tc := range []struct {
		name    string
		attempt int
		mutate  func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task
	}{
		{
			name: "same-content-version-edit", attempt: 1,
			mutate: func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task {
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET metadata=? WHERE id='upload'",
					`{"content":"canonical manual body","version":3}`,
				).Error)
				return task
			},
		},
		{
			name: "content-replacement", attempt: 1,
			mutate: func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task {
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET metadata=? WHERE id='upload'",
					`{"content":"replacement body","version":2}`,
				).Error)
				return task
			},
		},
		{
			name: "parse-status-pending", attempt: 1,
			mutate: func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task {
				require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='pending' WHERE id='upload'").Error)
				return task
			},
		},
		{
			name: "parse-status-draft", attempt: 1,
			mutate: func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task {
				require.NoError(t, db.Exec(
					"UPDATE knowledges SET parse_status='draft',metadata=? WHERE id='upload'",
					`{"content":"canonical manual body","version":2,"status":"draft"}`,
				).Error)
				return task
			},
		},
		{
			name: "later-first-attempt-when-originally-zero", attempt: 0,
			mutate: func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task {
				require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
					KnowledgeID: "upload", Attempt: 1, SpanID: "first-root", Name: "knowledge_processing",
					Kind: types.SpanKindRoot, Status: types.SpanStatusRunning,
				}).Error)
				return task
			},
		},
		{name: "old-proof-missing", attempt: 1, mutate: func(t *testing.T, _ *gorm.DB, task *asynq.Task) *asynq.Task {
			var payload types.SummaryGenerationPayload
			require.NoError(t, json.Unmarshal(task.Payload(), &payload))
			payload.ManualVersion = 0
			payload.ManualContentSHA256 = ""
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			return asynq.NewTask(task.Type(), body)
		}},
		{
			name: "old-proof-missing-even-with-stamped-root", attempt: 1,
			mutate: func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task {
				require.NoError(t, db.Exec(
					"UPDATE knowledge_processing_spans SET metadata=? WHERE span_id='legacy-root'",
					fmt.Sprintf(`{%q:%q}`, ordinaryManualSpanRevision,
						`{"version":2,"content_sha256":"`+
							fmt.Sprintf("%x", sha256.Sum256([]byte("canonical manual body")))+`"}`)).Error)
				var payload types.SummaryGenerationPayload
				require.NoError(t, json.Unmarshal(task.Payload(), &payload))
				payload.ManualVersion = 0
				payload.ManualContentSHA256 = ""
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				return asynq.NewTask(task.Type(), body)
			},
		},
		{name: "mismatched-version", attempt: 1, mutate: func(t *testing.T, _ *gorm.DB, task *asynq.Task) *asynq.Task {
			var payload types.SummaryGenerationPayload
			require.NoError(t, json.Unmarshal(task.Payload(), &payload))
			payload.ManualVersion = 1
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			return asynq.NewTask(task.Type(), body)
		}},
		{name: "mismatched-epoch", attempt: 1, mutate: func(t *testing.T, _ *gorm.DB, task *asynq.Task) *asynq.Task {
			var payload types.SummaryGenerationPayload
			require.NoError(t, json.Unmarshal(task.Payload(), &payload))
			payload.Attempt = payload.Attempt + 1
			body, err := json.Marshal(payload)
			require.NoError(t, err)
			return asynq.NewTask(task.Type(), body)
		}},
		{
			name: "forged-refresh-other-task-type", attempt: 1,
			mutate: func(_ *testing.T, _ *gorm.DB, task *asynq.Task) *asynq.Task {
				return asynq.NewTask(types.TypeKnowledgePostProcess, task.Payload())
			},
		},
		{
			name: "forged-proof-refresh-false", attempt: 1,
			mutate: func(t *testing.T, db *gorm.DB, task *asynq.Task) *asynq.Task {
				var payload types.SummaryGenerationPayload
				require.NoError(t, json.Unmarshal(task.Payload(), &payload))
				payload.Refresh = false
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				return asynq.NewTask(task.Type(), body)
			},
		},
		{name: "live-edit-during-handler", attempt: 1, mutate: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, middleware, web := seedOrdinaryCompletedManualFixture(t, metadata, tc.attempt)
			_, task, err := produceOrdinaryManualRefresh(web, t, db)
			require.NoError(t, err)
			if tc.mutate == nil {
				called := false
				err = middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
					repo := repository.NewKnowledgeRepository(db)
					_, readErr := repo.GetKnowledgeByID(ctx, 99, "upload")
					require.NoError(t, readErr)
					require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='pending' WHERE id='upload'").Error)
					_, readErr = repo.GetKnowledgeByID(ctx, 99, "upload")
					require.ErrorIs(t, readErr, types.ErrLegacySourceRestricted)
					called = true
					return readErr
				})(types.WithLegacyReadScope(context.Background()), task)
				require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
				require.True(t, called)
				return
			}
			task = tc.mutate(t, db, task)
			called := false
			err = middleware.WrapPrivateTaskHandler(func(context.Context, *asynq.Task) error {
				called = true
				return nil
			})(types.WithLegacyReadScope(context.Background()), task)
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
			require.ErrorIs(t, err, asynq.SkipRetry)
			require.False(t, called)
		})
	}
}

func TestOrdinaryAutomaticSummaryKeepsStampedRootRevision(t *testing.T) {
	db, middleware, _ := ordinaryTaskReadFixture(t)
	require.NoError(t, db.Exec(
		"UPDATE knowledges SET channel='api',type='manual',source='manual',file_path='',"+
			"parse_status='completed',metadata=? WHERE id='upload'",
		`{"content":"same text","version":2,"status":"publish"}`).Error)
	body, err := json.Marshal(types.ManualProcessPayload{
		TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload", Content: "same text", ManualVersion: 2,
	})
	require.NoError(t, err)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	attempt := 0
	err = middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
		_, attempt, err = tracker.OpenAttempt(ctx, "upload", "")
		require.NoError(t, err)
		return nil
	})(types.WithLegacyReadScope(context.Background()), asynq.NewTask(types.TypeManualProcess, body))
	require.NoError(t, err)
	require.Positive(t, attempt)
	payload, err := json.Marshal(types.SummaryGenerationPayload{
		TenantID: 99, KnowledgeBaseID: "public-kb", KnowledgeID: "upload", Attempt: attempt,
	})
	require.NoError(t, err)
	require.NotContains(t, string(payload), "manual_version")
	require.NotContains(t, string(payload), "manual_content_sha256")
	err = middleware.WrapPrivateTaskHandler(func(ctx context.Context, _ *asynq.Task) error {
		_, readErr := repository.NewKnowledgeRepository(db).GetKnowledgeByID(ctx, 99, "upload")
		require.NoError(t, readErr)
		return nil
	})(types.WithLegacyReadScope(context.Background()), asynq.NewTask(types.TypeSummaryGeneration, payload))
	require.NoError(t, err)
}

func TestOrdinaryManualSummaryRefreshProducerContracts(t *testing.T) {
	t.Run("no-summary", func(t *testing.T) {
		db, _, web := seedOrdinaryCompletedManualFixture(t,
			`{"content":"canonical manual body","version":2}`, 1)
		require.NoError(t, db.Exec("UPDATE knowledges SET summary_status='none' WHERE id='upload'").Error)
		repo := repository.NewKnowledgeRepository(db)
		knowledge, err := repo.GetKnowledgeByID(web, 99, "upload")
		require.NoError(t, err)
		enqueuer := &ordinarySummaryTaskEnqueuer{}
		tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
		err = enqueueSummaryRefresh(web, repo, enqueuer, repository.NewKnowledgeBaseRepository(db), tracker, knowledge)
		require.NoError(t, err)
		require.Empty(t, enqueuer.tasks)
		var stored struct{ SummaryStatus string }
		require.NoError(t, db.Raw("SELECT summary_status FROM knowledges WHERE id='upload'").Scan(&stored).Error)
		require.Equal(t, types.SummaryStatusNone, stored.SummaryStatus)
	})
	t.Run("missing-dependencies", func(t *testing.T) {
		db, _, web := seedOrdinaryCompletedManualFixture(t,
			`{"content":"canonical manual body","version":2}`, 1)
		repo := repository.NewKnowledgeRepository(db)
		knowledge, err := repo.GetKnowledgeByID(web, 99, "upload")
		require.NoError(t, err)
		err = enqueueSummaryRefresh(web, repo, nil, repository.NewKnowledgeBaseRepository(db), nil, knowledge)
		require.ErrorContains(t, err, "summary refresh dependencies are unavailable")
		var stored struct{ SummaryStatus string }
		require.NoError(t, db.Raw("SELECT summary_status FROM knowledges WHERE id='upload'").Scan(&stored).Error)
		require.Equal(t, types.SummaryStatusFailed, stored.SummaryStatus)
	})
	t.Run("nonmanual-refresh-has-no-manual-proof", func(t *testing.T) {
		db, _, web := seedOrdinaryCompletedManualFixture(t,
			`{"content":"canonical manual body","version":2}`, 1)
		require.NoError(t, db.Exec(
			"UPDATE knowledges SET type='file',source='',file_path='ordinary-upload',"+
				"parse_status='pending' WHERE id='upload'").Error)
		repo := repository.NewKnowledgeRepository(db)
		knowledge, err := repo.GetKnowledgeByID(web, 99, "upload")
		require.NoError(t, err)
		enqueuer := &ordinarySummaryTaskEnqueuer{}
		tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
		err = enqueueSummaryRefresh(web, repo, enqueuer, repository.NewKnowledgeBaseRepository(db), tracker, knowledge)
		require.NoError(t, err)
		require.Len(t, enqueuer.tasks, 1)
		var payload types.SummaryGenerationPayload
		require.NoError(t, json.Unmarshal(enqueuer.tasks[0].Payload(), &payload))
		require.True(t, payload.Refresh)
		require.Zero(t, payload.ManualVersion)
		require.Empty(t, payload.ManualContentSHA256)
		require.NotContains(t, string(enqueuer.tasks[0].Payload()), "manual_")
	})
}
