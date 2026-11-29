//go:build portal_lexical_scalar_operator

package service

import (
	"context"
	"errors"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

var (
	errPortalReadOnlyBinding = errors.New("read-only published snapshot dependencies unavailable")
	errPortalReadOnlyWrite   = errors.New("read-only published snapshot service cannot write")
)

// BindReadOnlyPublishedSnapshotReads attaches the existing persisted-source
// reader to an operator-owned Portal graph. It is NOT application startup or a
// replacement for EnablePersonalRecovery: no importer, dispatcher, parser,
// scheduler, manifest writer or listener is initialized. Callers must supply the
// same physical FileService and existing manifest directory as the serving app.
// The physical provider receives the normal ResourceCatalog decorator here.
// Missing dependencies fail instead of leaving personalRecovery nil.
func BindReadOnlyPublishedSnapshotReads(
	ctx context.Context, portal *PortalMCPKnowledge, db *gorm.DB, models interfaces.ModelService,
	shares interfaces.KBShareService, files interfaces.FileService, manifestRoot string,
) error {
	if portal == nil || portal.Knowledge == nil || portal.Chunks == nil || portal.personalRecovery != nil ||
		db == nil || db.Name() != "postgres" || shares == nil || files == nil ||
		!types.PrivateKBGuardsEnabled(db) || !types.LegacyReadGuardsEnabled(db) {
		return errPortalReadOnlyBinding
	}
	model, ok := models.(*modelService)
	if !ok || model == nil || model.personalRecovery != nil {
		return errPortalReadOnlyBinding
	}
	var readOnly string
	if err := db.WithContext(ctx).Raw("SHOW default_transaction_read_only").Scan(&readOnly).Error; err != nil {
		return err
	}
	if readOnly != "on" {
		return errPortalReadOnlyBinding
	}
	for _, table := range []any{
		&types.FeishuPersonalResource{}, &types.FeishuPersonalAttempt{}, &types.FeishuPersonalGrantEpoch{},
	} {
		if !db.Migrator().HasTable(table) {
			return errPortalReadOnlyBinding
		}
	}
	if !db.Migrator().HasColumn(&types.FeishuPersonalImport{}, "auth_mode") ||
		!db.Migrator().HasColumn(&types.FeishuPersonalAttempt{}, "application_id") {
		return errPortalReadOnlyBinding
	}
	store, err := openReadOnlyPersonalManifestStore(manifestRoot)
	if err != nil {
		return err
	}
	// Only dependencies reached by exactPublicReadContext, viewer checks and
	// exact/indexed local publication validation are present. They are the
	// existing implementations, not a new source-policy evaluator. The narrow
	// graph is retained privately by Portal and never exposed as a write API.
	catalog := NewResourceCatalog(repository.NewResourceRepository(db))
	knowledge := &knowledgeService{
		repo: portal.Knowledge, chunkRepo: portal.Chunks, modelService: models,
		kbShareService: shares, resourceCatalog: catalog,
		fileSvc: portalReadOnlyFiles{filesvc.NewResourceCatalogFileService(files, catalog)},
	}
	personal := NewFeishuPersonalService(db, repository.NewSystemSettingRepository(db), knowledge, nil, nil)
	recovery := &PersonalRecovery{
		service: personal, repo: repository.NewPersonalRecoveryRepository(db),
		store: store, shares: shares, lease: 30 * time.Second,
		firstCreateOnly: os.Getenv("FEISHU_PERSONAL_MVP_FIRST_CREATE") == "1",
	}
	recovery.repo.FirstCreateOnly = recovery.firstCreateOnly
	personal.recovery, knowledge.personalRecovery, model.personalRecovery = recovery, recovery, recovery
	BindPersonalPublishedSnapshotReads(portal, personal)
	return nil
}

func openReadOnlyPersonalManifestStore(root string) (*personalManifestStore, error) {
	if root == "" || !filepath.IsAbs(root) {
		return nil, errPortalReadOnlyBinding
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errPortalReadOnlyBinding
	}
	// Open/close the existing directory; do not mkdir, chmod or write-probe.
	directory, err := os.Open(resolved)
	if err != nil {
		return nil, err
	}
	if err := directory.Close(); err != nil {
		return nil, err
	}
	return &personalManifestStore{root: resolved}, nil
}

type portalReadOnlyFiles struct{ inner interfaces.FileService }

func (s portalReadOnlyFiles) CheckConnectivity(ctx context.Context) error {
	return s.inner.CheckConnectivity(ctx)
}

func (s portalReadOnlyFiles) GetFile(ctx context.Context, path string) (io.ReadCloser, error) {
	return s.inner.GetFile(ctx, path)
}

func (portalReadOnlyFiles) GetFileURL(context.Context, string) (string, error) {
	// The normal resource decorator can create a persisted bearer grant here.
	return "", errPortalReadOnlyWrite
}

func (portalReadOnlyFiles) SaveFile(context.Context, *multipart.FileHeader, uint64, string) (string, error) {
	return "", errPortalReadOnlyWrite
}

func (portalReadOnlyFiles) SaveBytes(context.Context, []byte, uint64, string, bool) (string, error) {
	return "", errPortalReadOnlyWrite
}
func (portalReadOnlyFiles) DeleteFile(context.Context, string) error { return errPortalReadOnlyWrite }
func (portalReadOnlyFiles) CopyFile(context.Context, string, uint64, string) (string, error) {
	return "", errPortalReadOnlyWrite
}
