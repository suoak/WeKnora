package businessdata

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// This is server-owned deployment input, never a management HTTP payload.
// The separately configured digest pins the reviewed file bytes; the evidence
// digest inside the file only records provenance and is not authorization.
type trustedSourceScopeDocument struct {
	Version        int                  `json:"version"`
	Binding        SourceScopeBinding   `json:"binding"`
	EvidenceSHA256 string               `json:"evidence_sha256"`
	Tables         []SourceTableMapping `json:"tables"`
}

// LoadTrustedSourceScopeFile loads server-owned approval bytes pinned by an external digest.
func LoadTrustedSourceScopeFile(path, approvedSHA256 string) (scope *TrustedSourceScope, scopeErr error) {
	fail := func() (*TrustedSourceScope, error) { return nil, codeError(CodeSourceUnavailable) }
	digest, err := hex.DecodeString(approvedSHA256)
	if err != nil || len(digest) != sha256.Size || approvedSHA256 == strings.Repeat("0", 64) || !filepath.IsAbs(path) {
		return fail()
	}
	file, err := os.Open(path)
	if err != nil {
		return fail()
	}
	defer func() {
		if err := file.Close(); err != nil {
			scope, scopeErr = nil, codeError(CodeSourceUnavailable)
		}
	}()
	stat, err := file.Stat()
	const maxBytes = 1 << 20
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > maxBytes {
		return fail()
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(raw) > maxBytes {
		return fail()
	}
	sum := sha256.Sum256(raw)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), approvedSHA256) {
		return fail()
	}
	if !trustedScopeFileKeys(raw) {
		return fail()
	}
	var document trustedSourceScopeDocument
	if decodeStrictObject(raw, &document) != nil || document.Version != 1 || len(document.Tables) != 9 {
		return fail()
	}
	return NewTrustedSourceScope(document.Binding, document.EvidenceSHA256, document.Tables)
}

// Struct decoding alone accepts case-folded aliases of JSON tags. Check the
// complete exact key contract first; fields is intentionally a dynamic map.
func trustedScopeFileKeys(raw []byte) bool {
	root, err := parseStrictJSON(raw)
	if err != nil || !trustedScopeExactKeys(root, "version", "binding", "evidence_sha256", "tables") {
		return false
	}
	binding, _ := root.member("binding")
	if !trustedScopeExactKeys(binding, "source_id", "host", "database", "tls_mode", "credential_key_id",
		"server_uuid", "port", "config_version", "catalog_version", "credential_version") {
		return false
	}
	tables, _ := root.member("tables")
	if tables == nil || tables.kind != kindArray {
		return false
	}
	for _, table := range tables.arr {
		if !trustedScopeExactKeys(table, "table_id", "physical_name", "fields") {
			return false
		}
	}
	return true
}

func trustedScopeExactKeys(object *jsonNode, keys ...string) bool {
	return object.ensureOnlyKeys(keys...) == nil && len(object.obj) == len(keys)
}
