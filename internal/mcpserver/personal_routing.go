package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/businessdata"
)

const personalReplayMaxBytes = 12 << 20

type personalFamily uint8

const (
	personalNeutralFamily personalFamily = iota
	personalProtocolFamily
	personalKnowledgeFamily
	personalBusinessRPCFamily
)

type personalPacket struct {
	family      personalFamily
	method      string
	tool        string
	id          json.RawMessage
	arguments   json.RawMessage
	invalid     bool
	callInvalid bool
	paramKeys   []string
}

// classifyPersonalPacket scans routing fields without constructing an argument
// map. Argument slices reference the bounded private replay buffer; no body,
// temporary file or client routing string reaches logs or trusted audit names.
func classifyPersonalPacket(body []byte) personalPacket {
	p := personalPacket{invalid: true}
	if len(body) > personalReplayMaxBytes || !utf8.Valid(body) {
		return p
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return p
	}
	seen := map[string]bool{}
	nodes := 0
	version := ""
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] || len(seen) >= 8 {
			return p
		}
		seen[name] = true
		switch name {
		case "jsonrpc":
			if d.Decode(&version) != nil {
				return p
			}
		case "method":
			if d.Decode(&p.method) != nil || len(p.method) > 128 {
				return p
			}
		case "id":
			p.id, err = personalRawValue(d, body, &nodes)
			if err != nil {
				return p
			}
		case "params":
			if scanPersonalParams(d, body, &p, &nodes) != nil {
				return p
			}
		default:
			return p
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return p
	}
	if _, err := d.Token(); err != io.EOF || version != "2.0" || p.method == "" {
		return p
	}
	p.invalid = false
	if p.method != "tools/call" {
		p.family = personalProtocolFamily
		return p
	}
	for _, key := range p.paramKeys {
		if key != "name" && key != "arguments" && key != "_meta" {
			p.callInvalid = true
		}
	}
	switch {
	case businessdata.IsBusinessToolName(p.tool):
		p.family = personalBusinessRPCFamily
	case personalKnownKnowledgeTool(p.tool):
		p.family = personalKnowledgeFamily
	default:
		p.family = personalNeutralFamily
	}
	return p
}

func scanPersonalParams(d *json.Decoder, body []byte, p *personalPacket, nodes *int) error {
	first, err := d.Token()
	if err == nil && first == nil {
		return nil
	}
	if err != nil || first != json.Delim('{') {
		return errors.New("invalid routing envelope")
	}
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] || len(seen) >= 16 {
			return errors.New("invalid routing envelope")
		}
		seen[name] = true
		p.paramKeys = append(p.paramKeys, name)
		switch name {
		case "name":
			value, err := d.Token()
			tool, ok := value.(string)
			if err != nil || !ok || len(tool) > 128 {
				return errors.New("invalid routing envelope")
			}
			p.tool = tool
		case "arguments":
			p.arguments, err = personalRawValue(d, body, nodes)
			if err != nil {
				return err
			}
		default:
			if skipPersonalRoutingValue(d, 0, nodes) != nil {
				return errors.New("invalid routing envelope")
			}
		}
	}
	last, err := d.Token()
	if err != nil || last != json.Delim('}') {
		return errors.New("invalid routing envelope")
	}
	return nil
}

func personalRawValue(d *json.Decoder, body []byte, nodes *int) (json.RawMessage, error) {
	start := int(d.InputOffset())
	for start < len(body) && (body[start] == ' ' || body[start] == '\n' || body[start] == '\r' || body[start] == '\t') {
		start++
	}
	if start >= len(body) || body[start] != ':' {
		return nil, errors.New("invalid routing envelope")
	}
	start++
	for start < len(body) && (body[start] == ' ' || body[start] == '\n' || body[start] == '\r' || body[start] == '\t') {
		start++
	}
	if err := skipPersonalRoutingValue(d, 0, nodes); err != nil {
		return nil, err
	}
	return body[start:int(d.InputOffset())], nil
}

func skipPersonalRoutingValue(d *json.Decoder, depth int, nodes *int) error {
	*nodes++
	if depth > 32 || *nodes > 65536 {
		return errors.New("routing envelope exceeds bounds")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		for d.More() {
			if _, err := d.Token(); err != nil {
				return err
			}
			if err := skipPersonalRoutingValue(d, depth+1, nodes); err != nil {
				return err
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		for d.More() {
			if err := skipPersonalRoutingValue(d, depth+1, nodes); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func personalKnownKnowledgeTool(name string) bool {
	switch name {
	case "list_knowledge_bases", "get_knowledge_base", "search_knowledge", "grep_chunks",
		"list_documents", "search_documents", "read_document", "wiki_search", "wiki_read_page", "wiki_index",
		"list_writable_knowledge_bases", "add_document", "upload_document",
		"get_document_processing_status", "delete_document":
		return true
	default:
		return false
	}
}
