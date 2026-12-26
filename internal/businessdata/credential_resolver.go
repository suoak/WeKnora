package businessdata

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"io"
	"strconv"
	"unicode/utf8"
)

// AES-GCM credential envelope (version 1). The envelope is stored in
// business_data_sources.credential_ciphertext and never contains plaintext:
//
//	byte 0        envelope version (credentialEnvelopeVersion)
//	bytes 1..12   random 12-byte GCM nonce
//	bytes 13..    AES-256-GCM ciphertext followed by the 16-byte tag
//
// The encrypted payload is:
//
//	uint16 big-endian username byte length | username (UTF-8) | password bytes
//
// The additional authenticated data binds the ciphertext to its exact
// database context: source_id, credential_key_id and credential_version.
// Moving a ciphertext to another source, key id or version fails GCM open.
const (
	credentialEnvelopeVersion  byte = 1
	credentialEnvelopeNonceLen      = 12
	credentialTagLen                = 16
	credentialEnvelopeHeader        = 1 + credentialEnvelopeNonceLen
	credentialUsernameMaxLen        = 255
	credentialPasswordMaxLen        = 1024
	credentialKeyIDMaxLen           = 128
	credentialAADPrefix             = "business-data-credential:v1\x00"
)

// credential errors are always fixed-code and opaque; each return gets a fresh
// *Error so no caller can observe or mutate shared state.
func credentialUnavailable() error { return codeError(CodeSourceUnavailable) }
func credentialInvalidArgs() error { return codeError(CodeInvalidArguments) }
func credentialCoordinator() error { return codeError(CodeCoordinatorUnavailable) }

// AESGCMCredentialResolver implements CredentialResolver with AES-256-GCM
// and an AAD-bound versioned envelope. The 32-byte key is a private copy of a
// trusted key value supplied by the application wiring (for example through a
// key-fetch function that reads the system AES key outside this package) or by
// tests. A nil, wrong-length or all-zero key fails closed with
// SOURCE_UNAVAILABLE; there is no plaintext fallback and failures never
// include credentials, ciphertext or key material.
type AESGCMCredentialResolver struct {
	configs *PGSourceConfigs
	key     []byte
}

// NewAESGCMCredentialResolver builds a resolver from a trusted 32-byte key.
// The key is copied so later caller mutation cannot change behavior. Any
// invalid key (nil, wrong length, all zero) fails closed with SOURCE_UNAVAILABLE.
func NewAESGCMCredentialResolver(configs *PGSourceConfigs, key []byte) (*AESGCMCredentialResolver, error) {
	copied, ok := copyAES256Key(key)
	if !ok {
		return nil, credentialUnavailable()
	}
	return &AESGCMCredentialResolver{configs: configs, key: copied}, nil
}

// NewAESGCMCredentialResolverFromFunc builds a resolver from a trusted
// key-fetch function. The function is invoked exactly once here; a nil function,
// a panic, or a returned nil/wrong-length/all-zero key fails closed with
// SOURCE_UNAVAILABLE. This lets the application wiring supply the system AES
// key without importing the wider application utility package into this
// package.
func NewAESGCMCredentialResolverFromFunc(
	configs *PGSourceConfigs, keyFn func() []byte,
) (*AESGCMCredentialResolver, error) {
	if keyFn == nil {
		return nil, credentialUnavailable()
	}
	key, ok := safeFetchAES256Key(keyFn)
	if !ok {
		return nil, credentialUnavailable()
	}
	return NewAESGCMCredentialResolver(configs, key)
}

func safeFetchAES256Key(keyFn func() []byte) (key []byte, ok bool) {
	defer func() {
		if recover() != nil {
			key = nil
			ok = false
		}
	}()
	return keyFn(), true
}

// SealCredential encrypts one synthetic or real source credential into the
// v1 AAD-bound envelope for storage in business_data_sources.credential_ciphertext.
// It is intended for trusted admin write paths; it never logs its inputs.
// Invalid arguments fail with INVALID_ARGUMENTS; key/randomness failures fail
// with SOURCE_UNAVAILABLE.
func (r *AESGCMCredentialResolver) SealCredential(
	sourceID, keyID string, version int64, username, password string,
) ([]byte, error) {
	if r == nil || !validAES256Key(r.key) {
		return nil, credentialUnavailable()
	}
	if !validCredentialSourceID(sourceID) || !validCredentialKeyID(keyID) ||
		version < 1 || version > 1<<40 {
		return nil, credentialInvalidArgs()
	}
	if !validCredentialUsername(username) || !validCredentialPassword(password) {
		return nil, credentialInvalidArgs()
	}
	envelope, err := sealCredentialEnvelope(r.key, credentialAAD(sourceID, keyID, version), username, password)
	if err != nil {
		return nil, credentialUnavailable()
	}
	return envelope, nil
}

// ResolveCredential reads the live credential reference and ciphertext from
// business_data_sources in one short bounded business-pool transaction,
// requires an enabled non-tombstoned source whose stored credential_key_id and
// credential_version match the requested reference, and decrypts the envelope
// with AAD bound to (sourceID, credentialKeyID, credentialVersion).
//
// The returned SecretMaterial.Generation is the source config_version (the
// value PGSecretProvider/PGExecutor compare against the endpoint generation),
// not credential_version.
func (r *AESGCMCredentialResolver) ResolveCredential(
	ctx context.Context, sourceID, credentialKeyID string, credentialVersion int64,
) (SecretMaterial, error) {
	if r == nil || r.configs == nil || r.configs.Control == nil {
		return SecretMaterial{}, credentialCoordinator()
	}
	if !validAES256Key(r.key) {
		return SecretMaterial{}, credentialUnavailable()
	}
	if !validCredentialSourceID(sourceID) || !validCredentialKeyID(credentialKeyID) ||
		credentialVersion < 1 || credentialVersion > 1<<40 {
		return SecretMaterial{}, credentialInvalidArgs()
	}
	if r.configs.Control.pools == nil || r.configs.Control.pools.business == nil {
		return SecretMaterial{}, credentialCoordinator()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := r.configs.now().Add(PGStatementTimeout)
	var row credentialSourceRow
	err := r.configs.Control.pools.withBusinessTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			if boundary := boundaryFromContext(txCtx); boundary != nil {
				if boundary.scope == nil {
					return credentialUnavailable()
				}
				// Lock the same live row before reading ciphertext. This exported
				// resolver cannot rely on PGSecretProvider having checked it.
				if _, err := readSourceRowTx(txCtx, tx, sourceID, true); err != nil {
					return credentialUnavailable()
				}
			}
			var rerr error
			row, rerr = readCredentialSourceRowTx(txCtx, tx, sourceID)
			return rerr
		})
	if err != nil {
		if code := CodeOf(err); code.Valid() && code != CodeInvalidArguments {
			return SecretMaterial{}, codeError(code)
		}
		return SecretMaterial{}, credentialUnavailable()
	}
	if !row.Enabled || row.Tombstone.Valid || row.ConfigVersion < 1 || row.CatalogVersion < 1 {
		return SecretMaterial{}, credentialUnavailable()
	}
	if row.CredentialKeyID != credentialKeyID || row.CredentialVersion != credentialVersion ||
		len(row.Ciphertext) == 0 {
		return SecretMaterial{}, credentialUnavailable()
	}
	username, password, oerr := openCredentialEnvelope(
		r.key, credentialAAD(sourceID, credentialKeyID, credentialVersion), row.Ciphertext)
	if oerr != nil {
		return SecretMaterial{}, credentialUnavailable()
	}
	return SecretMaterial{
		Username:   username,
		Password:   password,
		Generation: row.ConfigVersion,
	}, nil
}

type credentialSourceRow struct {
	Enabled           bool
	Tombstone         sql.NullTime
	ConfigVersion     int64
	CatalogVersion    int64
	CredentialKeyID   string
	CredentialVersion int64
	Ciphertext        []byte
}

func readCredentialSourceRowTx(
	ctx context.Context, tx *sql.Tx, sourceID string,
) (credentialSourceRow, error) {
	var row credentialSourceRow
	err := tx.QueryRowContext(ctx, `
SELECT enabled, tombstone_at, config_version, catalog_version,
       credential_key_id, credential_version, credential_ciphertext
FROM business_data_sources WHERE source_id = $1 FOR SHARE`, sourceID).
		Scan(&row.Enabled, &row.Tombstone, &row.ConfigVersion, &row.CatalogVersion,
			&row.CredentialKeyID, &row.CredentialVersion, &row.Ciphertext)
	if err != nil {
		return credentialSourceRow{}, err
	}
	return row, nil
}

func copyAES256Key(key []byte) ([]byte, bool) {
	if !validAES256Key(key) {
		return nil, false
	}
	copied := make([]byte, len(key))
	copy(copied, key)
	return copied, true
}

func validAES256Key(key []byte) bool {
	if len(key) != 32 {
		return false
	}
	var nonZero byte
	for i := range key {
		nonZero |= key[i]
	}
	return nonZero != 0
}

// validCredentialKeyID allows a bounded opaque reference id
// ([A-Za-z0-9._:-], 1..128 bytes). Whitespace, control characters, separators
// and longer values are rejected.
func validCredentialKeyID(keyID string) bool {
	if keyID == "" || len(keyID) > credentialKeyIDMaxLen {
		return false
	}
	for i := 0; i < len(keyID); i++ {
		c := keyID[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '_' || c == ':' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func validCredentialSourceID(sourceID string) bool {
	return sourceID != "" && len(sourceID) <= 128 &&
		utf8.ValidString(sourceID) && !containsControl(sourceID)
}

func validCredentialUsername(username string) bool {
	return username != "" && len(username) <= credentialUsernameMaxLen &&
		utf8.ValidString(username) && !containsControl(username)
}

func validCredentialPassword(password string) bool {
	return password != "" && len(password) <= credentialPasswordMaxLen
}

// credentialAAD constructs the deterministic additional authenticated data.
// Source and key ids are validated to contain no NUL/control bytes, so the
// NUL separators make the framing unambiguous.
func credentialAAD(sourceID, keyID string, version int64) []byte {
	aad := make([]byte, 0, len(credentialAADPrefix)+len(sourceID)+len(keyID)+24)
	aad = append(aad, credentialAADPrefix...)
	aad = append(aad, sourceID...)
	aad = append(aad, 0)
	aad = append(aad, keyID...)
	aad = append(aad, 0)
	aad = append(aad, strconv.FormatInt(version, 10)...)
	return aad
}

func encodeCredentialPayload(username, password string) ([]byte, error) {
	if len(username) > 0xffff {
		return nil, credentialInvalidArgs()
	}
	payload := make([]byte, 2+len(username)+len(password))
	binary.BigEndian.PutUint16(payload[:2], uint16(len(username)))
	copy(payload[2:], username)
	copy(payload[2+len(username):], password)
	return payload, nil
}

func decodeCredentialPayload(payload []byte) (string, string, error) {
	if len(payload) < 4 {
		return "", "", credentialUnavailable()
	}
	nameLen := int(binary.BigEndian.Uint16(payload[:2]))
	if nameLen <= 0 || nameLen > credentialUsernameMaxLen || len(payload) < 2+nameLen+1 {
		return "", "", credentialUnavailable()
	}
	username := string(payload[2 : 2+nameLen])
	password := string(payload[2+nameLen:])
	if !validCredentialUsername(username) || !validCredentialPassword(password) {
		return "", "", credentialUnavailable()
	}
	return username, password, nil
}

func sealCredentialEnvelope(key, aad []byte, username, password string) ([]byte, error) {
	if !validAES256Key(key) {
		return nil, credentialUnavailable()
	}
	payload, err := encodeCredentialPayload(username, password)
	if err != nil {
		return nil, credentialUnavailable()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, credentialUnavailable()
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || gcm.NonceSize() != credentialEnvelopeNonceLen {
		return nil, credentialUnavailable()
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, credentialUnavailable()
	}
	out := make([]byte, 0, credentialEnvelopeHeader+len(payload)+gcm.Overhead())
	out = append(out, credentialEnvelopeVersion)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, payload, aad)
	return out, nil
}

func openCredentialEnvelope(key, aad, envelope []byte) (string, string, error) {
	if !validAES256Key(key) {
		return "", "", credentialUnavailable()
	}
	if len(envelope) < credentialEnvelopeHeader+credentialTagLen+4 ||
		envelope[0] != credentialEnvelopeVersion {
		return "", "", credentialUnavailable()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", "", credentialUnavailable()
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || gcm.NonceSize() != credentialEnvelopeNonceLen || gcm.Overhead() != credentialTagLen {
		return "", "", credentialUnavailable()
	}
	nonce := envelope[1:credentialEnvelopeHeader]
	ciphertext := envelope[credentialEnvelopeHeader:]
	payload, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return "", "", credentialUnavailable()
	}
	return decodeCredentialPayload(payload)
}
