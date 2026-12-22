package businessdata

import (
	"testing"
)

func TestVisibleCatalogFilteringAndSourceDomain(t *testing.T) {
	cat := syntheticCatalog()
	cat.SourceID = "source-synthetic-1"
	g := syntheticGrant()
	g.SourceID = "source-synthetic-1"

	tables := VisibleTables(cat, g)
	found := false
	for _, tbl := range tables {
		if tbl.TableID == "disabled_table" {
			t.Fatalf("disabled table must never be discoverable")
		}
		if tbl.TableID == "sample_table" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected sample_table discoverable")
	}
	// Catalog listing output must not expose physical identifiers: the
	// business layer maps only TableID/actions; verify metadata helper.
	fields := VisibleFields(cat, g, "sample_table")
	if len(fields) == 0 {
		t.Fatalf("expected visible fields")
	}
	for _, f := range fields {
		if f.FieldID == "hidden_value" {
			t.Fatalf("hidden_value has no schema/discover grant and must not be listed")
		}
	}
	// Revoking field schema hides it.
	g2 := syntheticGrant()
	g2.SourceID = "source-synthetic-1"
	fg := g2.Tables["sample_table"].Fields["label"]
	fg.Schema = false
	g2.Tables["sample_table"].Fields["label"] = fg
	for _, f := range VisibleFields(cat, g2, "sample_table") {
		if f.FieldID == "label" {
			t.Fatalf("label schema revoked must be hidden")
		}
	}
	// Source mismatch: grant for another source cannot use this catalog.
	gOther := syntheticGrant()
	gOther.SourceID = "source-synthetic-2"
	if got := VisibleTables(cat, gOther); len(got) != 0 {
		t.Fatalf("cross-source catalog listing must be empty")
	}
	if got := VisibleFields(cat, gOther, "sample_table"); len(got) != 0 {
		t.Fatalf("cross-source schema listing must be empty")
	}
	if got := VisibleRelations(cat, gOther, "sample_table"); len(got) != 0 {
		t.Fatalf("cross-source relations must be empty")
	}
	// Empty grant source cannot use source-bound catalog.
	gEmpty := syntheticGrant()
	gEmpty.SourceID = ""
	if got := VisibleTables(cat, gEmpty); len(got) != 0 {
		t.Fatalf("empty source grant must not see source-bound catalog")
	}
	// Disabled source yields empty visible sets.
	gOff := syntheticGrant()
	gOff.SourceID = "source-synthetic-1"
	gOff.SourceEnabled = false
	if len(VisibleTables(cat, gOff)) != 0 || len(VisibleFields(cat, gOff, "sample_table")) != 0 ||
		len(VisibleRelations(cat, gOff, "sample_table")) != 0 {
		t.Fatalf("disabled source must hide every catalog object")
	}

	// Relations visible only when join keys are granted.
	rels := VisibleRelations(cat, g, "sample_table")
	if len(rels) != 1 || rels[0].RelationID != "verified_child" {
		t.Fatalf("unexpected visible relations: %+v", rels)
	}
	gNoJoin := syntheticGrant()
	gNoJoin.SourceID = "source-synthetic-1"
	fg2 := gNoJoin.Tables["child_table"].Fields["parent_id"]
	fg2.Join = false
	gNoJoin.Tables["child_table"].Fields["parent_id"] = fg2
	if got := VisibleRelations(cat, gNoJoin, "sample_table"); len(got) != 0 {
		t.Fatalf("relation must hide when target join key has no join grant")
	}

	// Compile with mismatched source must fail closed.
	q, err := DecodeQuery(mustJSON(t, sampleQuery(nil)), cat, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q, cat, gOther, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("cross-source compile must deny, got %v", err)
	}
	cq, err := Compile(q, cat, g, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("matching source compile: %v", err)
	}
	if cq.SourceID() != "source-synthetic-1" {
		t.Fatalf("compiled source id = %q", cq.SourceID())
	}
}

func TestRowPolicyFailClosed(t *testing.T) {
	cat := syntheticCatalog()
	g := syntheticGrant()
	// Configured row policy with no trusted implementation must fail closed.
	tg := g.Tables["sample_table"]
	tg.RowPolicyID = "policy-1"
	tg.RowPolicySupported = false
	g.Tables["sample_table"] = tg
	if AuthorizeFieldUse(g, "sample_table", "id", UseProject) {
		t.Fatalf("unsupported row policy must deny field use")
	}
	foundSample := false
	for _, tbl := range VisibleTables(cat, g) {
		if tbl.TableID == "sample_table" {
			foundSample = true
		}
	}
	if foundSample {
		t.Fatalf("unsupported row policy must hide sample_table")
	}
	q, err := DecodeQuery(mustJSON(t, sampleQuery(nil)), cat, DefaultQueryLimits())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := Compile(q, cat, g, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("unsupported row policy compile must deny, got %v", err)
	}
	// Configured row policy must stay fail-closed even if a caller sets the
	// legacy supported boolean: the compiler has no policy AST to bind, so
	// no unfiltered SQL may be produced.
	tg.RowPolicySupported = true
	g.Tables["sample_table"] = tg
	if _, err := Compile(q, cat, g, DefaultQueryLimits()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("row policy with supported flag must still deny, got %v", err)
	}
	// Empty policy id with unsupported flag is not a false rejection.
	tg2 := syntheticGrant().Tables["sample_table"]
	tg2.RowPolicyID = ""
	tg2.RowPolicySupported = false
	g2 := syntheticGrant()
	g2.Tables["sample_table"] = tg2
	if _, err := Compile(q, cat, g2, DefaultQueryLimits()); err != nil {
		t.Fatalf("no row policy should compile: %v", err)
	}
}

func TestGrantDerivationIgnoresQueryReferencesSlice(t *testing.T) {
	cat := syntheticCatalog()
	limits := DefaultQueryLimits()
	// A hand-built Query claiming no references (or forged references) is
	// still checked from its AST by derive/compile.
	q, err := DecodeQuery(mustJSON(t, sampleQuery(map[string]any{
		"where": map[string]any{"field": "hidden_value", "op": "eq", "value": "a"},
	})), cat, limits)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	q.References = nil // caller just cleared references to try to bypass ACL
	if err := AuthorizeQuery(q, cat, syntheticGrant()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("cleared references must still deny, got %v", err)
	}
	if _, err := Compile(q, cat, syntheticGrant(), limits); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("cleared references compile must deny, got %v", err)
	}
	// Forged in-grant references for an un-granted filter field must not help.
	q2, err := DecodeQuery(mustJSON(t, sampleQuery(map[string]any{
		"where": map[string]any{"field": "hidden_value", "op": "eq", "value": "a"},
	})), cat, limits)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	q2.References = []Reference{{Use: UseFilter, TableID: "sample_table", FieldID: "id"}}
	if err := AuthorizeQuery(q2, cat, syntheticGrant()); CodeOf(err) != CodePermissionDenied {
		t.Fatalf("forged references must still deny, got %v", err)
	}
}
