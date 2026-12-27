package businessdata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reviewScopeDocument(t *testing.T) trustedSourceScopeDocument {
	t.Helper()
	seed, _, _ := syntheticSourceScope(t)
	doc := trustedSourceScopeDocument{Version: 1, Binding: seed.binding, EvidenceSHA256: strings.Repeat("1", 64)}
	for _, name := range []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine"} {
		doc.Tables = append(
			doc.Tables,
			SourceTableMapping{TableID: name, PhysicalName: name, Fields: map[string]string{"id": "id"}},
		)
	}
	return doc
}

func reviewScopeFile(t *testing.T, raw []byte) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "synthetic-approval.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return path, hex.EncodeToString(sum[:])
}

func TestTrustedSourceScopeApprovedFileAndRuntimeAssembly(t *testing.T) {
	raw, err := json.Marshal(reviewScopeDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	path, digest := reviewScopeFile(t, raw)
	scope, err := LoadTrustedSourceScopeFile(path, digest)
	if err != nil || len(scope.tables) != 9 {
		t.Fatal("approved deployment file refused")
	}
	calls := 0
	_, err = BuildRuntimeAssembly(
		context.Background(),
		RuntimeAssemblyConfig{
			Assembly: AssemblyConfig{
				PersonalMCPEnabled:       true,
				BusinessFamilyConfigured: true,
				IdentityAvailable:        true,
			},
			PGDSN:             "postgres://synthetic@127.0.0.1:1/synthetic",
			InstanceID:        "synthetic",
			SourceID:          scope.binding.SourceID,
			SourceScopeFile:   path,
			SourceScopeSHA256: digest,
			SystemKeyFunc:     func() []byte { calls++; return nil },
		},
	)
	if CodeOf(err) != CodeSourceUnavailable || calls != 1 {
		t.Fatal("approved scope did not reach key initialization")
	}
	calls = 0
	_, err = BuildRuntimeAssembly(
		context.Background(),
		RuntimeAssemblyConfig{
			Assembly:          AssemblyConfig{PersonalMCPEnabled: true, BusinessFamilyConfigured: true},
			PGDSN:             "postgres://synthetic@127.0.0.1:1/synthetic",
			InstanceID:        "synthetic",
			SourceID:          "wrong-source",
			SourceScopeFile:   path,
			SourceScopeSHA256: digest,
			SystemKeyFunc:     func() []byte { calls++; return nil },
		},
	)
	if CodeOf(err) != CodeSourceUnavailable || calls != 0 {
		t.Fatal("wrong source approval touched key or pools")
	}
	if err := os.WriteFile(path, append(raw, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTrustedSourceScopeFile(path, digest); CodeOf(err) != CodeSourceUnavailable {
		t.Fatal("unpinned deployment bytes admitted")
	}
}

func TestTrustedSourceScopeFileRejectsMalformedOrUnauthorized(t *testing.T) {
	for _, name := range []string{
		"unknown", "duplicate", "missing_uuid",
		"eight_tables", "zero_evidence", "bad_digest", "relative",
		"missing_file", "directory", "oversize",
	} {
		t.Run(name, func(t *testing.T) {
			doc := reviewScopeDocument(t)
			if name == "missing_uuid" {
				doc.Binding.ServerUUID = ""
			}
			if name == "eight_tables" {
				doc.Tables = doc.Tables[:8]
			}
			if name == "zero_evidence" {
				doc.EvidenceSHA256 = strings.Repeat("0", 64)
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if name == "unknown" {
				raw = append([]byte(`{"unknown":true,`), raw[1:]...)
			}
			if name == "duplicate" {
				raw = append([]byte(`{"version":1,`), raw[1:]...)
			}
			path, digest := reviewScopeFile(t, raw)
			if name == "bad_digest" {
				digest = strings.Repeat("0", 64)
			}
			if name == "relative" {
				path = "relative-canary"
			}
			if name == "missing_file" {
				path = filepath.Join(filepath.Dir(path), "missing-canary")
			}
			if name == "directory" {
				path = filepath.Dir(path)
			}
			if name == "oversize" {
				// Valid JSON plus whitespace must still obey the byte cap.
				padded := append(raw, []byte(strings.Repeat(" ", (1<<20)+1-len(raw)))...)
				path, digest = reviewScopeFile(t, padded)
			}
			if _, err := LoadTrustedSourceScopeFile(path, digest); CodeOf(err) != CodeSourceUnavailable ||
				strings.Contains(err.Error(), "canary") {
				t.Fatal("malformed/unapproved deployment file admitted or exposed")
			}
		})
	}
}
