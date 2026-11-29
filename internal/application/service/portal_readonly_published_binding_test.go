package service

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func readOnlyBindingFixture(t *testing.T) (*PortalMCPKnowledge, *gorm.DB, sqlmock.Sqlmock, interfaces.ModelService,
	interfaces.KBShareService, interfaces.FileService,
) {
	t.Helper()
	conn, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()); _ = conn.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{DisableAutomaticPing: true})
	require.NoError(t, err)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	kbs := repository.NewKnowledgeBaseRepository(db)
	knowledge, chunks := repository.NewKnowledgeRepository(db), repository.NewChunkRepository(db)
	portal := &PortalMCPKnowledge{Knowledge: knowledge, Chunks: chunks}
	models := NewModelService(repository.NewModelRepository(db), kbs, nil, nil, nil, nil)
	shares := NewKBShareService(repository.NewKBShareRepository(db), repository.NewOrganizationRepository(db),
		kbs, knowledge, chunks, nil)
	return portal, db, mock, models, shares, filesvc.NewLocalFileService(t.TempDir(), "")
}

func expectReadOnlyBindingMetadata(mock sqlmock.Sqlmock, readOnly string) {
	mock.ExpectQuery("SHOW default_transaction_read_only").
		WillReturnRows(sqlmock.NewRows([]string{"default_transaction_read_only"}).AddRow(readOnly))
	if readOnly != "on" {
		return
	}
	for range 5 {
		mock.ExpectQuery(`(?i)SELECT count\(\*\) FROM information_schema\.(tables|columns)`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	}
}

func TestPortalReadOnlyPublishedBindingInitializesReaderWithoutWrites(t *testing.T) {
	portal, db, mock, models, shares, files := readOnlyBindingFixture(t)
	root := t.TempDir()
	before, err := os.Stat(root)
	require.NoError(t, err)
	expectReadOnlyBindingMetadata(mock, "on")
	require.NoError(
		t,
		BindReadOnlyPublishedSnapshotReads(context.Background(), portal, db, models, shares, files, root),
	)
	require.NotNil(t, portal.personalRecovery)
	require.Same(t, portal.personalRecovery, models.(*modelService).personalRecovery)
	knowledge := portal.personalRecovery.service.knowledge.(*knowledgeService)
	require.Same(t, portal.personalRecovery, knowledge.personalRecovery)
	require.Nil(t, knowledge.task)
	require.Nil(t, knowledge.taskInspector)
	require.NotNil(t, knowledge.resourceCatalog)
	_, ok := knowledge.fileSvc.(portalReadOnlyFiles)
	require.True(t, ok)
	after, err := os.Stat(root)
	require.NoError(t, err)
	require.Equal(t, before.ModTime(), after.ModTime(), "no staging write-probe may run")
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.ErrorIs(t, BindReadOnlyPublishedSnapshotReads(context.Background(), portal, db,
		models, shares, files, root), errPortalReadOnlyBinding, "do not overwrite another live source binding")
}

func TestPortalReadOnlyPublishedBindingRefusesMissingDependencies(t *testing.T) {
	for _, scenario := range []string{"writable-db", "missing-stage"} {
		t.Run(scenario, func(t *testing.T) {
			portal, db, mock, models, shares, files := readOnlyBindingFixture(t)
			root := filepath.Join(t.TempDir(), "not-created")
			if scenario == "writable-db" {
				expectReadOnlyBindingMetadata(mock, "off")
			} else {
				expectReadOnlyBindingMetadata(mock, "on")
			}
			require.Error(t, BindReadOnlyPublishedSnapshotReads(context.Background(), portal, db,
				models, shares, files, root))
			require.Nil(t, portal.personalRecovery)
			require.Nil(t, models.(*modelService).personalRecovery)
			_, err := os.Stat(root)
			require.True(t, os.IsNotExist(err), "a read-only initializer must never create the missing store")
		})
	}
}

func TestPortalReadOnlyPublishedBindingDoesNotBypassUnverifiedPersonalReceipt(t *testing.T) {
	portal, db, mock, models, shares, files := readOnlyBindingFixture(t)
	ctx := fixture.Key("A", 1, 1, true)
	// This illustrates the old incomplete graph: a nil recovery never verifies
	// the publication. The new graph must invoke the existing receipt reader.
	_, err := portal.publishedDocumentContext(ctx, "personal-doc")
	require.NoError(t, err)
	expectReadOnlyBindingMetadata(mock, "on")
	require.NoError(t, BindReadOnlyPublishedSnapshotReads(ctx, portal, db, models, shares, files, t.TempDir()))
	mock.ExpectQuery(`SELECT count\(\*\) FROM "task_pending_ops"`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`SELECT \* FROM "task_pending_ops"`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "scope_id", "tenant_id", "op", "payload"}).
			AddRow(1, "personal-doc", 1, "failed", []byte(`{"knowledge_id":"personal-doc"}`)))
	_, err = portal.publishedDocumentContext(ctx, "personal-doc")
	require.ErrorIs(t, err, errPersonalExactDocument)
	// Both real production and the operator use the same ordinary local-source
	// middleware; binding recovery must not silently change that product mode.
	_, err = portal.publishedDocumentContext(types.WithLocalSourceContentRead(ctx), "personal-doc")
	require.NoError(t, err)
}

func TestPortalReadOnlyPublishedFileAdapterNeverMintsOrWrites(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "body.txt"), []byte("synthetic"), 0o600))
	files := portalReadOnlyFiles{filesvc.NewLocalFileService(root, "")}
	ctx := context.Background()
	reader, err := files.GetFile(ctx, "local://body.txt")
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "synthetic", string(data))
	_, err = files.GetFileURL(ctx, "local://body.txt")
	require.ErrorIs(t, err, errPortalReadOnlyWrite)
	_, err = files.SaveBytes(ctx, []byte("changed"), 1, "body.txt", false)
	require.ErrorIs(t, err, errPortalReadOnlyWrite)
	_, err = files.CopyFile(ctx, "local://body.txt", 1, "document")
	require.ErrorIs(t, err, errPortalReadOnlyWrite)
	require.ErrorIs(t, files.DeleteFile(ctx, "local://body.txt"), errPortalReadOnlyWrite)
	actual, err := os.ReadFile(filepath.Join(root, "body.txt"))
	require.NoError(t, err)
	require.Equal(t, []byte("synthetic"), actual)
}
