package businessdata

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"strings"
	"testing"
)

func testCredentialKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func TestAESGCMCredentialResolverKeyValidation(t *testing.T) {
	cfg := NewPGSourceConfigs(nil)
	zero := make([]byte, 32)
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"nil key", nil},
		{"empty key", []byte{}},
		{"short key", make([]byte, 31)},
		{"long key", make([]byte, 33)},
		{"all zero key", zero},
	} {
		if _, err := NewAESGCMCredentialResolver(cfg, tc.key); CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("%s: err=%v want SOURCE_UNAVAILABLE", tc.name, err)
		}
	}
	if _, err := NewAESGCMCredentialResolver(cfg, testCredentialKey()); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
	// The key is copied: mutating the caller slice later must not affect sealing.
	key := testCredentialKey()
	resolver, err := NewAESGCMCredentialResolver(cfg, key)
	if err != nil {
		t.Fatal(err)
	}
	env, err := resolver.SealCredential("source-1", "key-1", 2, "synthetic-ro", "synthetic-pass")
	if err != nil {
		t.Fatal(err)
	}
	for i := range key {
		key[i] = 0
	}
	username, password, err := openCredentialEnvelope(
		testCredentialKey(), credentialAAD("source-1", "key-1", 2), env)
	if err != nil || username != "synthetic-ro" || password != "synthetic-pass" {
		t.Fatalf("sealed envelope changed after caller key mutation: user=%q pw=%q err=%v", username, password, err)
	}
}

func TestAESGCMCredentialResolverFromFunc(t *testing.T) {
	cfg := NewPGSourceConfigs(nil)
	// A nil function fails closed.
	if _, err := NewAESGCMCredentialResolverFromFunc(cfg, nil); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("nil key func err=%v want SOURCE_UNAVAILABLE", err)
	}
	// A panicking function fails closed without leaking.
	if _, err := NewAESGCMCredentialResolverFromFunc(cfg, func() []byte {
		panic("synthetic key fetch panic")
	}); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("panicking key func err=%v want SOURCE_UNAVAILABLE", err)
	}
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"nil key", nil},
		{"short key", make([]byte, 31)},
		{"long key", make([]byte, 33)},
		{"all zero key", make([]byte, 32)},
	} {
		_, err := NewAESGCMCredentialResolverFromFunc(cfg, func() []byte { return tc.key })
		if CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("%s err=%v want SOURCE_UNAVAILABLE", tc.name, err)
		}
	}
	// The function is invoked exactly once and the returned key is copied.
	calls := 0
	fetched := testCredentialKey()
	resolver, err := NewAESGCMCredentialResolverFromFunc(cfg, func() []byte {
		calls++
		return fetched
	})
	if err != nil {
		t.Fatalf("valid key func rejected: %v", err)
	}
	if calls != 1 {
		t.Fatalf("key func calls=%d want 1", calls)
	}
	env, err := resolver.SealCredential("source-1", "key-1", 1, "synthetic-ro", "synthetic-pass")
	if err != nil {
		t.Fatal(err)
	}
	for i := range fetched {
		fetched[i] = 0
	}
	if err := sameSealedPlain(env, "source-1", "key-1", 1, "synthetic-ro", "synthetic-pass"); err != nil {
		t.Fatalf("func-supplied key envelopes diverged: %v", err)
	}
}

func sameSealedPlain(env []byte, sourceID, keyID string, version int64, wantUser, wantPass string) error {
	user, pass, err := openCredentialEnvelope(testCredentialKey(), credentialAAD(sourceID, keyID, version), env)
	if err != nil {
		return err
	}
	if user != wantUser || pass != wantPass {
		return errors.New("plaintext mismatch")
	}
	return nil
}

func TestAESGCMCredentialRoundTripAndTamper(t *testing.T) {
	resolver, err := NewAESGCMCredentialResolver(NewPGSourceConfigs(nil), testCredentialKey())
	if err != nil {
		t.Fatal(err)
	}
	const (
		sourceID = "source-synthetic-1"
		keyID    = "synthetic-key-id"
		version  = int64(2)
		user     = "synthetic-ro"
		pass     = "synthetic-pass-canary-7f3a"
	)
	env, err := resolver.SealCredential(sourceID, keyID, version, user, pass)
	if err != nil {
		t.Fatalf("SealCredential: %v", err)
	}
	if len(env) < credentialEnvelopeHeader+credentialTagLen+4 || env[0] != credentialEnvelopeVersion {
		t.Fatalf("unexpected envelope shape: len=%d", len(env))
	}
	if strings.Contains(string(env), pass) || strings.Contains(string(env), user) {
		t.Fatal("sealed envelope must not contain plaintext credential")
	}
	aad := credentialAAD(sourceID, keyID, version)
	gotUser, gotPass, err := openCredentialEnvelope(testCredentialKey(), aad, env)
	if err != nil || gotUser != user || gotPass != pass {
		t.Fatalf("open round trip user=%q pass=%q err=%v", gotUser, gotPass, err)
	}

	// AAD binding: swapping source_id, key_id or version must fail open.
	for _, tc := range []struct {
		name string
		aad  []byte
	}{
		{"cross source", credentialAAD("source-other", keyID, version)},
		{"cross key id", credentialAAD(sourceID, "other-key-id", version)},
		{"cross version", credentialAAD(sourceID, keyID, version+1)},
	} {
		if _, _, err := openCredentialEnvelope(testCredentialKey(), tc.aad, env); CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("%s: err=%v want SOURCE_UNAVAILABLE", tc.name, err)
		}
	}
	// Wrong key must fail.
	otherKey := testCredentialKey()
	otherKey[0] ^= 0xff
	if _, _, err := openCredentialEnvelope(otherKey, aad, env); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("wrong key err=%v want SOURCE_UNAVAILABLE", err)
	}
	// Tampering with ciphertext, tag, nonce or version byte must fail.
	for _, tc := range []struct {
		name string
		edit func([]byte) []byte
	}{
		{"tamper ciphertext", func(b []byte) []byte {
			c := append([]byte(nil), b...)
			c[credentialEnvelopeHeader] ^= 0x01
			return c
		}},
		{"tamper tag", func(b []byte) []byte {
			c := append([]byte(nil), b...)
			c[len(c)-1] ^= 0x01
			return c
		}},
		{"tamper nonce", func(b []byte) []byte {
			c := append([]byte(nil), b...)
			c[1] ^= 0x01
			return c
		}},
		{"tamper version byte", func(b []byte) []byte {
			c := append([]byte(nil), b...)
			c[0] = 2
			return c
		}},
		{"truncated", func(b []byte) []byte {
			return append([]byte(nil), b[:credentialEnvelopeHeader+credentialTagLen+3]...)
		}},
		{"empty", func([]byte) []byte { return nil }},
	} {
		_, _, oerr := openCredentialEnvelope(testCredentialKey(), aad, tc.edit(env))
		if CodeOf(oerr) != CodeSourceUnavailable {
			t.Fatalf("%s: err=%v want SOURCE_UNAVAILABLE", tc.name, oerr)
		}
	}
}

func TestAESGCMCredentialSealValidationAndCanary(t *testing.T) {
	resolver, err := NewAESGCMCredentialResolver(NewPGSourceConfigs(nil), testCredentialKey())
	if err != nil {
		t.Fatal(err)
	}
	const passCanary = "canary-secret-do-not-leak-9c2d"
	badArgs := []struct {
		name            string
		sourceID, keyID string
		version         int64
		user, pass      string
	}{
		{"empty source", "", "key-1", 1, "u", "p"},
		{"source control char", "src\x00x", "key-1", 1, "u", "p"},
		{"source invalid utf8", "src\xff", "key-1", 1, "u", "p"},
		{"oversized source", strings.Repeat("s", 129), "key-1", 1, "u", "p"},
		{"empty key id", "source-1", "", 1, "u", "p"},
		{"key id whitespace", "source-1", "key 1", 1, "u", "p"},
		{"key id control", "source-1", "key\x01", 1, "u", "p"},
		{"key id slash", "source-1", "key/1", 1, "u", "p"},
		{"oversized key id", "source-1", strings.Repeat("k", 129), 1, "u", "p"},
		{"zero version", "source-1", "key-1", 0, "u", "p"},
		{"negative version", "source-1", "key-1", -1, "u", "p"},
		{"huge version", "source-1", "key-1", 1 << 41, "u", "p"},
		{"empty username", "source-1", "key-1", 1, "", passCanary},
		{"username control", "source-1", "key-1", 1, "u\x00", passCanary},
		{"oversized username", "source-1", "key-1", 1, strings.Repeat("u", 256), "p"},
		{"empty password", "source-1", "key-1", 1, "u", ""},
		{"oversized password", "source-1", "key-1", 1, "u", strings.Repeat("p", 1025)},
	}
	for _, tc := range badArgs {
		_, err := resolver.SealCredential(tc.sourceID, tc.keyID, tc.version, tc.user, tc.pass)
		if CodeOf(err) != CodeInvalidArguments {
			t.Fatalf("%s: err=%v want INVALID_ARGUMENTS", tc.name, err)
		}
		if err != nil && (strings.Contains(err.Error(), passCanary) ||
			(tc.keyID != "" && strings.Contains(err.Error(), tc.keyID))) {
			t.Fatalf("%s: error leaked credential material: %v", tc.name, err)
		}
	}
	// Nil resolver and invalid internal key fail closed with fixed codes and
	// never include secrets.
	var nilResolver *AESGCMCredentialResolver
	_, nerr := nilResolver.SealCredential("source-1", "key-1", 1, "u", passCanary)
	if CodeOf(nerr) != CodeSourceUnavailable {
		t.Fatalf("nil resolver err=%v want SOURCE_UNAVAILABLE", nerr)
	}
	broken := &AESGCMCredentialResolver{key: []byte("short")}
	_, err = broken.SealCredential("source-1", "key-1", 1, "user-canary", passCanary)
	if CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("broken key err=%v want SOURCE_UNAVAILABLE", err)
	}
	if err != nil && (strings.Contains(err.Error(), passCanary) || strings.Contains(err.Error(), "user-canary")) {
		t.Fatalf("error leaked credential material: %v", err)
	}
	if resolver == nil {
		t.Fatal("resolver must be constructed")
	}
	var _ CredentialResolver = resolver
}

func TestAESGCMCredentialDecodeRejectsEmptyFields(t *testing.T) {
	// Craft structurally valid sealed envelopes with empty username/password
	// by encrypting directly; decode must still reject them.
	key := testCredentialKey()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	aad := credentialAAD("source-1", "key-1", 1)
	seal := func(payload []byte) []byte {
		nonce := make([]byte, gcm.NonceSize())
		for i := range nonce {
			nonce[i] = byte(i + 1)
		}
		out := []byte{credentialEnvelopeVersion}
		out = append(out, nonce...)
		return gcm.Seal(out, nonce, payload, aad)
	}
	for _, payload := range [][]byte{
		{0, 0, 'p'},         // empty username (nameLen=0)
		{0, 0},              // truncated / no password
		{0, 0, 5, 'a', 'b'}, // username longer than payload
	} {
		if _, _, err := openCredentialEnvelope(key, aad, seal(payload)); CodeOf(err) != CodeSourceUnavailable {
			t.Fatalf("payload %x: err=%v want SOURCE_UNAVAILABLE", payload, err)
		}
	}
}

func TestAESGCMCredentialResolveInvalidInputs(t *testing.T) {
	ctx := context.Background()
	var nilResolver *AESGCMCredentialResolver
	if _, err := nilResolver.ResolveCredential(ctx, "source-1", "key-1", 1); CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("nil resolver err=%v want COORDINATOR_UNAVAILABLE", err)
	}
	noControl := &AESGCMCredentialResolver{key: testCredentialKey()}
	if _, err := noControl.ResolveCredential(ctx, "source-1", "key-1", 1); CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("nil configs err=%v want COORDINATOR_UNAVAILABLE", err)
	}
	withControl := &AESGCMCredentialResolver{
		configs: NewPGSourceConfigs(&PGBeginAdmission{}),
		key:     testCredentialKey(),
	}
	if _, err := withControl.ResolveCredential(ctx, "", "key-1", 1); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("empty source err=%v want INVALID_ARGUMENTS", err)
	}
	if _, err := withControl.ResolveCredential(ctx, "source-1", "", 1); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("empty key id err=%v want INVALID_ARGUMENTS", err)
	}
	if _, err := withControl.ResolveCredential(ctx, "source-1", "key-1", 0); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("zero version err=%v want INVALID_ARGUMENTS", err)
	}
	if _, err := withControl.ResolveCredential(ctx, "source-1", "key-1", 1); CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("nil pools err=%v want COORDINATOR_UNAVAILABLE", err)
	}
	badKey := &AESGCMCredentialResolver{
		configs: NewPGSourceConfigs(&PGBeginAdmission{}),
		key:     make([]byte, 32),
	}
	if _, err := badKey.ResolveCredential(ctx, "source-1", "key-1", 1); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("all-zero key err=%v want SOURCE_UNAVAILABLE", err)
	}
}

func TestAESGCMCredentialAADFraming(t *testing.T) {
	a := credentialAAD("a", "b", 1)
	b := credentialAAD("ab", "", 1)
	if string(a) == string(b) {
		t.Fatal("AAD framing must separate source and key id fields")
	}
	if !strings.HasPrefix(string(a), credentialAADPrefix) {
		t.Fatal("AAD prefix missing")
	}
	if strings.Contains(credentialAADPrefix, "business-id") {
		t.Fatal("unexpected prefix content")
	}
	// AAD must be deterministic.
	first := credentialAAD("s", "k", 7)
	second := credentialAAD("s", "k", 7)
	if !bytes.Equal(first, second) {
		t.Fatal("AAD must be deterministic")
	}
}

// ---- PG-backed test (runs in the synthetic PostgreSQL CI workflow) ----

func TestPGSourceAESCredentialRoundTrip(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	key := testCredentialKey()
	configs := NewPGSourceConfigs(f.control)
	resolver, err := NewAESGCMCredentialResolver(configs, key)
	if err != nil {
		t.Fatal(err)
	}
	const (
		keyID   = "synthetic-key-id"
		pass    = "synthetic-pass"
		user    = "synthetic-ro"
		version = int64(2)
	)
	sealed, err := resolver.SealCredential(f.sourceID, keyID, version, user, pass)
	if err != nil {
		t.Fatalf("SealCredential: %v", err)
	}
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources
SET credential_key_id = $2, credential_version = $3, credential_ciphertext = $4
WHERE source_id = $1`, f.sourceID, keyID, version, sealed); err != nil {
		t.Fatal(err)
	}

	// ResolveCredential decrypts and reports the source config_version as
	// Generation; PGSecretProvider enforces that generation matches.
	material, err := resolver.ResolveCredential(ctx, f.sourceID, keyID, version)
	if err != nil || material.Username != user || material.Password != pass ||
		material.Generation != f.sourceGen {
		t.Fatalf("ResolveCredential=%+v err=%v", material, err)
	}
	provider := NewPGSecretProvider(configs, resolver)
	got, err := provider.Resolve(ctx, f.sourceID, f.sourceGen)
	if err != nil || got.Username != user || got.Password != pass || got.Generation != f.sourceGen {
		t.Fatalf("PGSecretProvider.Resolve=%+v err=%v", got, err)
	}
	if _, err := provider.Resolve(ctx, f.sourceID, f.sourceGen+1); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("wrong generation err=%v want SOURCE_UNAVAILABLE", err)
	}
	// Requesting a credential_version that does not match the persisted row fails.
	if _, err := resolver.ResolveCredential(ctx, f.sourceID, keyID, version+1); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("wrong credential version err=%v want SOURCE_UNAVAILABLE", err)
	}
	// Requesting a credential_key_id that does not match the persisted row fails.
	_, kerr := resolver.ResolveCredential(ctx, f.sourceID, "other-key-id", version)
	if CodeOf(kerr) != CodeSourceUnavailable {
		t.Fatalf("wrong key id err=%v want SOURCE_UNAVAILABLE", kerr)
	}

	// AAD source binding: a second source with the same key id/version and a
	// copied ciphertext must not decrypt because the AAD binds source_id.
	const secondSource = "source-synthetic-2"
	if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_sources
 (source_id, logical_id, enabled, host, port, database_name, tls_mode, server_uuid,
  config_version, catalog_version, credential_key_id, credential_version,
  credential_ciphertext)
VALUES ($1, $2, true, '127.0.0.1', 3306, 'synth', '', 'uuid-synthetic-source-2',
        3, 1, $3, $4, $5)`,
		secondSource, secondSource, keyID, version, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveCredential(ctx, secondSource, keyID, version); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("cross-source ciphertext copy err=%v want SOURCE_UNAVAILABLE", err)
	}

	// Tampered ciphertext fails GCM authentication.
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET credential_ciphertext=$2 WHERE source_id=$1`,
		f.sourceID, tampered); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveCredential(ctx, f.sourceID, keyID, version); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("tampered ciphertext err=%v want SOURCE_UNAVAILABLE", err)
	}

	// Disabled source fails closed with a valid ciphertext still stored.
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_sources
SET credential_ciphertext=$2, enabled=false
WHERE source_id=$1`, f.sourceID, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveCredential(ctx, f.sourceID, keyID, version); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("disabled source err=%v want SOURCE_UNAVAILABLE", err)
	}
	if _, err := provider.Resolve(ctx, f.sourceID, f.sourceGen); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("disabled source provider err=%v want SOURCE_UNAVAILABLE", err)
	}

	// Enabled runtime assembly builds a working metadata-wired Service and
	// closes idempotently.
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET enabled=true WHERE source_id=$1`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	assembly, err := BuildRuntimeAssembly(ctx, RuntimeAssemblyConfig{
		Assembly: AssemblyConfig{
			PersonalMCPEnabled: true, BusinessFamilyConfigured: true,
		},
		PGDSN: f.dsn, InstanceID: "instance-w2-test", SourceID: f.sourceID,
		SystemKey: key,
	})
	if err != nil {
		t.Fatalf("BuildRuntimeAssembly: %v", err)
	}
	if !assembly.Enabled() || assembly.Executor == nil || assembly.Metadata == nil ||
		assembly.Resolver == nil || assembly.Observer == nil || assembly.Sessions == nil {
		t.Fatalf("enabled assembly incomplete: %+v", assembly)
	}
	if err := assembly.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := assembly.Close(); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
}
