package businessdata

import "testing"

func TestBusinessDataPersonalMetadataSchemas(t *testing.T) {
	for _, tc := range []struct {
		tool       ToolName
		raw, table string
		valid      bool
	}{
		{ToolListDataTables, `{}`, "", true},
		{ToolListDataTables, `{"source_id":"client-source"}`, "", false},
		{ToolListDataTables, `null`, "", false},
		{ToolGetTableSchema, `{"table_id":"sample_table"}`, "sample_table", true},
		{ToolGetTableSchema, `{"table_id":"sample_table","table_id":"other"}`, "", false},
		{ToolGetTableSchema, `{"table_id":"Bad-Table"}`, "", false},
		{ToolGetTableSchema, `{}`, "", false},
	} {
		table, err := DecodeMetadataArguments(tc.tool, []byte(tc.raw))
		if (err == nil) != tc.valid || table != tc.table {
			t.Fatalf("metadata schema tool=%s valid=%v", tc.tool, err == nil)
		}
	}
	if IsBusinessToolName(string(ToolUnknown)) || !IsAuditedBusinessToolName(string(ToolUnknown)) {
		t.Fatal("neutral denial must never be advertised or executable")
	}
}
