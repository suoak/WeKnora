package businessdata

// DecodeMetadataArguments validates the precise D0 metadata schemas. The
// HTTP adapter uses errors to request audited denial, never to skip BEGIN.
func DecodeMetadataArguments(tool ToolName, raw []byte) (string, error) {
	if len(raw) > DefaultRequestMaxBytes {
		return "", codeError(CodeInvalidArguments)
	}
	root, err := parseStrictJSON(raw)
	if err != nil || root.kind != kindObject {
		return "", codeError(CodeInvalidArguments)
	}
	switch tool {
	case ToolListDataTables:
		if root.ensureOnlyKeys() != nil {
			return "", codeError(CodeInvalidArguments)
		}
		return "", nil
	case ToolGetTableSchema:
		if root.ensureOnlyKeys("table_id") != nil {
			return "", codeError(CodeInvalidArguments)
		}
		table, ok := root.member("table_id")
		if !ok || table.kind != kindString || !IsValidIdentifier(table.str) {
			return "", codeError(CodeInvalidArguments)
		}
		return table.str, nil
	default:
		return "", codeError(CodeInvalidArguments)
	}
}
