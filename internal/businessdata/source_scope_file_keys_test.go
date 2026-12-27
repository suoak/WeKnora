package businessdata

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTrustedSourceScopeFileExactKeyContract(t *testing.T) {
	for _, level := range []string{"root", "binding", "table"} {
		keys := map[string][]string{
			"root": {"version", "binding", "evidence_sha256", "tables"},
			"binding": {
				"source_id", "host", "database", "tls_mode", "credential_key_id", "server_uuid",
				"port", "config_version", "catalog_version", "credential_version",
			},
			"table": {"table_id", "physical_name", "fields"},
		}[level]
		for _, key := range keys {
			for _, mutation := range []string{"replace", "dual_before", "dual_after"} {
				t.Run(level+"/"+key+"/"+mutation, func(t *testing.T) {
					raw := reviewMutateScopeKey(t, level, key, mutation)
					// Establish that digest or semantic validation cannot explain refusal.
					var loose trustedSourceScopeDocument
					if err := json.Unmarshal(raw, &loose); err != nil {
						t.Fatal(err)
					}
					if _, err := NewTrustedSourceScope(loose.Binding, loose.EvidenceSHA256, loose.Tables); err != nil {
						t.Fatal("counterexample is not otherwise semantically valid")
					}
					path, digest := reviewScopeFile(t, raw) // Pin each mutated byte sequence separately.
					scope, err := LoadTrustedSourceScopeFile(path, digest)
					if scope != nil || CodeOf(err) != CodeSourceUnavailable {
						t.Fatal("case-folded approval key admitted")
					}
				})
			}
		}
	}
}

func TestTrustedSourceScopeFileRequiredKeys(t *testing.T) {
	for level, keys := range map[string][]string{
		"root": {"version", "binding", "evidence_sha256", "tables"},
		"binding": {
			"source_id", "host", "database", "tls_mode", "credential_key_id", "server_uuid",
			"port", "config_version", "catalog_version", "credential_version",
		},
		"table":      {"table_id", "physical_name", "fields"},
		"last_table": {"table_id", "physical_name", "fields"},
	} {
		for _, key := range keys {
			t.Run(level+"/"+key, func(t *testing.T) {
				raw := reviewMutateScopeKey(t, level, key, "missing")
				if trustedScopeFileKeys(raw) {
					t.Fatal("incomplete exact key set accepted")
				}
				path, digest := reviewScopeFile(t, raw)
				if scope, err := LoadTrustedSourceScopeFile(path, digest); scope != nil ||
					CodeOf(err) != CodeSourceUnavailable {
					t.Fatal("missing required approval key admitted")
				}
			})
		}
	}
	for _, name := range []string{"dynamic_fields", "invalid_logical_field", "invalid_version"} {
		t.Run(name, func(t *testing.T) {
			doc := reviewScopeDocument(t)
			doc.Tables[0].Fields["additional_id"] = "additional_column"
			if name == "invalid_logical_field" {
				doc.Tables[0].Fields["bad-key"] = "other_column"
			}
			if name == "invalid_version" {
				doc.Version = 2
			}
			raw, err := json.Marshal(doc)
			if err != nil || !trustedScopeFileKeys(raw) {
				t.Fatal("exact keys rejected a dynamic fields map")
			}
			path, digest := reviewScopeFile(t, raw)
			scope, err := LoadTrustedSourceScopeFile(path, digest)
			if name == "dynamic_fields" {
				if err != nil || scope == nil || len(scope.tables["one"].Fields) != 2 {
					t.Fatal("dynamic fields no longer supported")
				}
			} else if scope != nil || CodeOf(err) != CodeSourceUnavailable {
				t.Fatal("exact keys bypassed existing semantic validation")
			}
		})
	}
}

func reviewMutateScopeKey(t *testing.T, level, key, mutation string) []byte {
	t.Helper()
	raw, err := json.Marshal(reviewScopeDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	object := root
	var tables []json.RawMessage
	if level == "binding" {
		object = nil
		err = json.Unmarshal(root["binding"], &object)
	}
	if level == "table" || level == "last_table" {
		err = json.Unmarshal(root["tables"], &tables)
		if err == nil {
			object = nil
			index := 0
			if level == "last_table" {
				index = len(tables) - 1
			}
			err = json.Unmarshal(tables[index], &object)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	value := object[key]
	delete(object, key)
	base, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	member := `"` + strings.ToUpper(key) + `":` + string(value)
	canonical := `"` + key + `":` + string(value)
	if mutation == "dual_before" {
		member = canonical + "," + member
	}
	if mutation == "dual_after" {
		member += "," + canonical
	}
	changed := json.RawMessage("{" + member + "," + string(base[1:]))
	if mutation == "missing" {
		changed = base
	}
	switch level {
	case "root":
		return changed
	case "binding":
		root["binding"] = changed
	case "table", "last_table":
		index := 0
		if level == "last_table" {
			index = len(tables) - 1
		}
		tables[index] = changed
		root["tables"], err = json.Marshal(tables)
	}
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
