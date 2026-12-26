package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPersonalRoutingKeepsLargeContentAndBusinessSeparate(t *testing.T) {
	content := strings.Repeat("x", 2<<20)
	body := []byte(`{"params":{"arguments":{"content":"` + content + `"},"name":"upload_document"},` +
		`"method":"tools/call","id":"upload","jsonrpc":"2.0"}`)
	p := classifyPersonalPacket(body)
	if p.invalid || p.family != personalKnowledgeFamily || p.tool != "upload_document" {
		t.Fatal("late routing name lost existing content upload family")
	}
	var arguments struct {
		Content string `json:"content"`
	}
	if json.Unmarshal(p.arguments, &arguments) != nil || arguments.Content != content {
		t.Fatal("replay arguments changed")
	}
	for _, tc := range []struct {
		body    string
		family  personalFamily
		invalid bool
	}{
		{
			`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"query_business_data","arguments":{}} ,"id":7}`,
			personalBusinessRPCFamily, false,
		},
		{`{"jsonrpc":"2.0","method":"tools/list","id":7}`, personalProtocolFamily, false},
		{
			`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"not_a_trusted_tool"},"id":7}`,
			personalNeutralFamily, false,
		},
		{
			`{"jsonrpc":"2.0","method":"tools/call",` +
				`"params":{"name":"read_document","name":"query_business_data"},"id":7}`,
			personalNeutralFamily, true,
		},
		{`{"jsonrpc":"2.0","method":"tools/call","method":"ping","id":7}`, personalNeutralFamily, true},
		{`[]`, personalNeutralFamily, true},
		{
			`{"jsonrpc":"2.0","method":"tools/call","params":{"name":null},"id":7}`,
			personalNeutralFamily, true,
		},
	} {
		p := classifyPersonalPacket([]byte(tc.body))
		if p.family != tc.family || p.invalid != tc.invalid {
			t.Fatalf("unexpected routing result for %s", tc.body)
		}
	}
}
