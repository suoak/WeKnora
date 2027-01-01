package container

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAutomaticIncidentPublicKeyOptionalReadOnlyAndPrivateMaterialRejected(t *testing.T) {
	t.Setenv("FEISHU_SYNC_RECOVERY_APPROVAL_KEY_FILE", "")
	t.Setenv("FEISHU_SYNC_RECOVERY_APPROVAL_PUBLIC_KEY_FILE", "")
	_, reason, err := automaticIncidentPublicKey()
	require.Error(t, err)
	require.Empty(t, reason, "unconfigured key must stay silent and not fail startup")
	public, private, err := ed25519.GenerateKey(rand.Reader) // Fixture only.
	require.NoError(t, err)
	encoded, err := x509.MarshalPKIXPublicKey(public)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "existing-public.pem")
	original := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: encoded})
	require.NoError(t, os.WriteFile(path, original, 0o600))
	t.Setenv("FEISHU_SYNC_RECOVERY_APPROVAL_PUBLIC_KEY_FILE", path)
	loaded, reason, err := automaticIncidentPublicKey()
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Equal(t, public, loaded)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
	t.Setenv("FEISHU_SYNC_RECOVERY_APPROVAL_KEY_FILE", "must-not-be-read")
	_, reason, err = automaticIncidentPublicKey()
	require.Error(t, err)
	require.Equal(t, "private_key_env_forbidden", reason)
	t.Setenv("FEISHU_SYNC_RECOVERY_APPROVAL_KEY_FILE", "")
	t.Setenv("FEISHU_SYNC_RECOVERY_APPROVAL_PUBLIC_KEY_FILE", filepath.Join(t.TempDir(), "missing.pem"))
	_, reason, err = automaticIncidentPublicKey()
	require.Error(t, err)
	require.Equal(t, "stat_failed", reason)
	t.Setenv("FEISHU_SYNC_RECOVERY_APPROVAL_PUBLIC_KEY_FILE", path)
	secret, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	require.NoError(
		t,
		os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret}), 0o600),
	)
	_, reason, err = automaticIncidentPublicKey()
	require.Error(t, err)
	require.Equal(t, "invalid_pem", reason)
	require.NoError(
		t,
		os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("bad")}), 0o600),
	)
	_, reason, err = automaticIncidentPublicKey()
	require.Error(t, err)
	require.Equal(t, "invalid_public_key", reason)
}
