package service

import (
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAssetPrivateKBLocalCreationDoesNotAuthorizeUnsafeOAuth(t *testing.T) {
	f := v2PostgresFixture(t)
	require.NoError(t, f.db.AutoMigrate(&types.KnowledgeBase{}))
	f.s.kbs = &v2QuickKB{db: f.db}
	cfg, err := f.s.app(f.ctx)
	require.NoError(t, err)
	// Reproduce a previously stored configuration whose temporary callback
	// admission has expired. Configuration writes still validate callbacks.
	cfg.RedirectURI = "http://192.0.2.41/feishu/callback"
	t.Setenv("FEISHU_TEST_HTTP_CALLBACK_EXPIRES_AT", "2000-01-01T00:00:00Z")
	t.Setenv("FEISHU_INTERNAL_HTTP_CALLBACK_ENABLED", "")
	require.False(t, cfg.modeEnabled(types.FeishuUserOAuth))
	require.Error(t, validateFeishuApp(cfg))
	cipher, err := sealFeishu(cfg)
	require.NoError(t, err)
	encoded, err := json.Marshal(cipher)
	require.NoError(t, err)
	row, err := f.s.settings.Get(f.ctx, feishuAppSetting)
	require.NoError(t, err)
	row.Value = types.JSON(encoded)
	require.NoError(t, f.s.settings.Upsert(f.ctx, row))

	kb, err := f.s.CreatePrivateKnowledgeBase(f.ctx, "local private asset boundary")
	require.NoError(t, err)
	owner, err := types.PrivateKBOwner(f.db, kb.ID)
	require.NoError(t, err)
	require.Equal(t, "A", owner)
	_, err = f.s.kbs.GetKnowledgeBaseByID(f.userContext("B"), kb.ID)
	require.Error(t, err, "space membership must not replace the private owner")
	_, err = f.s.Authorize(f.ctx)
	require.Error(t, err, "local creation cannot authorize an unsafe OAuth callback")
	t.Setenv("FEISHU_ACCESS_V2_ENABLED", "")
	_, err = f.s.CreatePrivateKnowledgeBase(f.ctx, "disabled rollout")
	require.Error(t, err, "local creation still respects the deployment capability gate")
}
