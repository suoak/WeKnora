package container

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// An absent key leaves operational recovery disabled. This never grants an
// administrator source permissions, changes rollout scope or resumes a queue.
func configureFeishuRecovery(db *gorm.DB, c *feishusynccontrol.Controller) error {
	feishusynccontrol.InstallRecovery(nil)
	c.ApprovedConsumers = feishusynccontrol.ApprovedConsumers(c.Client)
	if c.Config.AutomaticService {
		keys, ok := repository.NewTenantAPIKeyRepository(db).(feishusynccontrol.AutomaticSourceKeyScopes)
		if !ok {
			return feishusynccontrol.ErrNotReady
		}
		manager, err := feishusynccontrol.NewAutomaticServiceManager(c, db, keys)
		if err != nil {
			return err
		}
		// Optional existing PUBLIC key: invalid/missing disables only the
		// administrative incident endpoints, never ordinary service startup.
		// Log only a fixed reason classification when configured material fails.
		public, reason, keyErr := automaticIncidentPublicKey()
		if keyErr == nil {
			if err := manager.ConfigureAutomaticIncidentKey(public); err != nil {
				logger.Errorf(
					context.Background(),
					"[FeishuSafety] incident verification key disabled reason=install_rejected",
				)
			}
		} else if reason != "" {
			logger.Errorf(
				context.Background(),
				"[FeishuSafety] incident verification key disabled reason=%s",
				reason,
			)
		}
		feishusynccontrol.InstallRecovery(manager)
		return nil
	}
	if os.Getenv("FEISHU_SYNC_RECOVERY_APPROVAL_KEY_FILE") != "" {
		return feishusynccontrol.ErrRecoveryRejected
	}
	path := os.Getenv("FEISHU_SYNC_RECOVERY_APPROVAL_PUBLIC_KEY_FILE")
	if path == "" {
		if types.ApprovedSyncLaneEnabled() {
			return feishusynccontrol.ErrRecoveryRejected
		}
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 4096 {
		return feishusynccontrol.ErrRecoveryRejected
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	block, rest := pem.Decode(key)
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return feishusynccontrol.ErrRecoveryRejected
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return feishusynccontrol.ErrRecoveryRejected
	}
	public, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return feishusynccontrol.ErrRecoveryRejected
	}
	m, err := feishusynccontrol.NewRecoveryManager(
		c,
		public,
		func(ctx context.Context, id string) (feishusynccontrol.RecoveryFacts, error) {
			return feishusynccontrol.RecoveryFactsFromDatabase(ctx, db, id)
		},
	)
	if err != nil {
		return err
	}
	m.ConfigureSteadyAuthority(
		func(ctx context.Context, source, actor string) (feishusynccontrol.SourceManagementAuthority, error) {
			return feishusynccontrol.SourceManagementFromDatabase(ctx, db, source, actor)
		},
	)
	m.ConfigureArchivedTerminal(func(ctx context.Context, payloads []types.DataSourceSyncPayload) (bool, error) {
		seen := map[string]types.DataSourceSyncPayload{}
		var keys [][]any
		for _, p := range payloads {
			if old, ok := seen[p.SyncLogID]; ok {
				if old.DataSourceID != p.DataSourceID || old.TenantID != p.TenantID {
					return false, nil
				}
				continue
			}
			seen[p.SyncLogID] = p
			keys = append(keys, []any{p.SyncLogID, p.DataSourceID, p.TenantID})
		}
		if len(keys) == 0 {
			return true, nil
		}
		var count int64
		err := db.WithContext(ctx).Model(&types.SyncLog{}).
			Where("(id,data_source_id,tenant_id) IN ?", keys).
			Where("execution_claimed=false AND status IN ?",
				[]string{"success", "partial", "failed", "canceled", "deferred"}).
			Count(&count).Error
		return count == int64(len(keys)), err
	})
	m.ConfigureSharedQueueProof(
		func(ctx context.Context, p types.DataSourceSyncPayload) (feishusynccontrol.SharedQueueTaskProof, error) {
			return feishusynccontrol.SharedQueueProofFromDatabase(ctx, db, p)
		},
	)
	var saved *feishusynccontrol.NormalServiceRecord
	var setting types.SystemSetting
	readErr := db.WithContext(context.Background()).
		First(&setting, "key=?", feishusynccontrol.NormalServiceSetting).Error
	if readErr == nil {
		saved = &feishusynccontrol.NormalServiceRecord{}
		if err := json.Unmarshal(setting.Value, saved); err != nil {
			return err
		}
	} else if !errors.Is(readErr, gorm.ErrRecordNotFound) {
		return readErr
	}
	if err := m.ConfigureNormalService(
		func(ctx context.Context, tx *gorm.DB, source, config string) (feishusynccontrol.NormalSourceAuthority, error) {
			return feishusynccontrol.NormalSourceFromDatabase(ctx, db, tx, source, config)
		},
		func(ctx context.Context, record feishusynccontrol.NormalServiceRecord,
			previous *feishusynccontrol.NormalServiceRecord,
		) error {
			return feishusynccontrol.StoreNormalServiceRecord(ctx, db, record, previous)
		}, saved,
	); err != nil {
		return err
	}
	normal, err := m.NormalServiceActive(context.Background())
	if err != nil {
		return err
	}
	// Incident continuation still requires a fresh runtime-bound approval.
	// A separately activated normal service keeps its durable authorization
	// across graceful worker replacement; it never resumes an operator pause.
	if types.ApprovedSyncLaneEnabled() && !normal {
		if err := c.Client.SetNX(context.Background(), "asynq:{approved_sync}:paused", "approved_sync_frozen", 0).
			Err(); err != nil {
			return err
		}
	}
	feishusynccontrol.InstallRecovery(m)
	return nil
}

func automaticIncidentPublicKey() (ed25519.PublicKey, string, error) {
	if os.Getenv("FEISHU_SYNC_RECOVERY_APPROVAL_KEY_FILE") != "" {
		return nil, "private_key_env_forbidden", feishusynccontrol.ErrRecoveryRejected
	}
	path := os.Getenv("FEISHU_SYNC_RECOVERY_APPROVAL_PUBLIC_KEY_FILE")
	if path == "" {
		return nil, "", feishusynccontrol.ErrRecoveryRejected
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, "stat_failed", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 4096 {
		return nil, "invalid_file_mode_or_size", feishusynccontrol.ErrRecoveryRejected
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "read_failed", err
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, "invalid_pem", feishusynccontrol.ErrRecoveryRejected
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, "invalid_public_key", feishusynccontrol.ErrRecoveryRejected
	}
	public, ok := parsed.(ed25519.PublicKey)
	if !ok || len(public) != ed25519.PublicKeySize {
		return nil, "invalid_public_key", feishusynccontrol.ErrRecoveryRejected
	}
	return public, "", nil
}
