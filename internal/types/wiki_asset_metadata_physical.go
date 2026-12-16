package types

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"strings"

	"gorm.io/gorm"
)

var wikiAssetFolderColumns = []string{
	"id", "tenant_id", "knowledge_base_id", "parent_id", "name", "path", "depth", "sort_order",
	"origin", "retain_empty", "created_at", "updated_at", "deleted_at",
}

type wikiSQLiteCell [2]string // exact SQLite typeof and hex(CAST(value AS BLOB))

func wikiMetadataPhysicalColumns(kind string) (string, []string, error) {
	switch kind {
	case "page":
		return "wiki_pages", wikiAssetMetadataColumns[:], nil
	case "folder":
		return "wiki_folders", wikiAssetFolderColumns, nil
	default:
		return "", nil, ErrAssetNotVisible
	}
}

func wikiSQLiteRawCells(db *gorm.DB, kind, id string, tenant uint64, kb string) ([]wikiSQLiteCell, error) {
	table, columns, err := wikiMetadataPhysicalColumns(kind)
	if err != nil {
		return nil, err
	}
	selects := make([]string, 0, len(columns)*2)
	for _, name := range columns {
		column := `metadata_row."` + name + `"`
		selects = append(selects, "typeof("+column+")", "hex(CAST("+column+" AS BLOB))")
	}
	cells := make([]wikiSQLiteCell, len(columns))
	values := make([]any, 0, len(columns)*2)
	for i := range cells {
		values = append(values, &cells[i][0], &cells[i][1])
	}
	rows, err := db.Raw("SELECT "+strings.Join(selects, ",")+" FROM "+table+" metadata_row "+
		"WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", id, tenant, kb).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrAssetNotVisible
	}
	if err := rows.Scan(values...); err != nil {
		return nil, err
	}
	if rows.Next() {
		return nil, ErrAssetNotVisible
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cells, nil
}

func wikiSQLiteCellsHash(cells []wikiSQLiteCell) (string, error) {
	if cells == nil {
		sum := sha256.Sum256([]byte("null"))
		return hex.EncodeToString(sum[:]), nil
	}
	digest := sha256.New()
	digest.Write([]byte("["))
	for i, cell := range cells {
		switch cell[0] {
		case "null", "integer", "real", "text", "blob":
		default:
			return "", ErrAssetNotVisible
		}
		if len(cell[1])%2 != 0 || len(cell[1]) > wikiMetadataEncodedLimit {
			return "", &WikiMetadataReadBudgetError{}
		}
		for _, c := range cell[1] {
			if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'F') {
				return "", ErrAssetNotVisible
			}
		}
		if i > 0 {
			digest.Write([]byte(","))
		}
		digest.Write([]byte(`["`))
		wikiMetadataHashString(digest, cell[0])
		digest.Write([]byte(`","`))
		wikiMetadataHashString(digest, cell[1])
		digest.Write([]byte(`"]`))
	}
	digest.Write([]byte("]"))
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// Hash the exact JSON cell-array representation without allocating a second
// body-sized JSON/[]byte buffer. SQLite typeof/hex strings need no escaping.
func wikiMetadataHashString(digest hash.Hash, value string) {
	var buffer [4096]byte
	for len(value) > 0 {
		n := copy(buffer[:], value)
		digest.Write(buffer[:n])
		value = value[n:]
	}
}

// WikiAssetMetadataPhysicalDigest reads only one exact internal identity and
// returns a hash, never a body or permission. SQLite preserves type/byte/NULL
// identity separately from the typed-Go receipt digest.
func WikiAssetMetadataPhysicalDigest(db *gorm.DB, kind, id string, tenant uint64, kb string) (string, error) {
	if db.Name() == "sqlite" {
		cells, err := wikiSQLiteRawCells(db, kind, id, tenant, kb)
		if err != nil {
			return "", err
		}
		return wikiSQLiteCellsHash(cells)
	}
	table, _, err := wikiMetadataPhysicalColumns(kind)
	if err != nil {
		return "", err
	}
	expression, err := WikiAssetMetadataNavigationDigestSQL(kind, "metadata_row")
	if err != nil {
		return "", err
	}
	var digest string
	err = db.Raw("SELECT "+expression+" FROM "+table+" metadata_row WHERE id=? AND tenant_id=? "+
		"AND knowledge_base_id=? AND deleted_at IS NULL", id, tenant, kb).Row().Scan(&digest)
	return digest, err
}

// CanonicalWikiAssetMetadataPayload validates the private protocol before
// canonicalizing only its body-free transport, never a business row/body.
func CanonicalWikiAssetMetadataPayload(db *gorm.DB, payload []byte) (string, string, error) {
	r, err := ParseWikiAssetMetadataReceipt(payload)
	if err != nil {
		return "", "", err
	}
	if db.Name() == "sqlite" {
		canonical, err := json.Marshal(r)
		if err != nil {
			return "", "", err
		}
		hash := sha256.Sum256(canonical)
		return string(canonical), hex.EncodeToString(hash[:]), nil
	}
	var canonical, key string
	err = db.Raw(`SELECT ?::jsonb::text,encode(pg_catalog.sha256(convert_to(?::jsonb::text,'UTF8')),'hex')`,
		string(payload), string(payload)).Row().Scan(&canonical, &key)
	if err == nil {
		_, err = ParseWikiAssetMetadataReceipt([]byte(canonical))
	}
	return canonical, key, err
}

func WikiAssetMetadataImmutablePhysicalDigest(db *gorm.DB, p *WikiPage) (string, error) {
	if db.Name() != "sqlite" {
		expression, err := WikiAssetMetadataImmutableDigestSQL("metadata_row")
		if err != nil {
			return "", err
		}
		var digest string
		err = db.Raw("SELECT "+expression+" FROM wiki_pages metadata_row WHERE id=? AND tenant_id=? "+
			"AND knowledge_base_id=? AND deleted_at IS NULL", p.ID, p.TenantID, p.KnowledgeBaseID).Row().Scan(&digest)
		return digest, err
	}
	cells, err := wikiSQLiteRawCells(db, "page", p.ID, p.TenantID, p.KnowledgeBaseID)
	if err != nil {
		return "", err
	}
	immutable := make([]wikiSQLiteCell, 0, 23)
	for i, name := range wikiAssetMetadataColumns {
		if name != "in_links" && name != "out_links" && name != "updated_at" && name != "status" {
			immutable = append(immutable, cells[i])
		}
	}
	return wikiSQLiteCellsHash(immutable)
}

func WikiAssetMetadataParentPhysicalDigest(db *gorm.DB, id string, tenant uint64, kb string) (string, error) {
	if db.Name() != "sqlite" {
		expression, err := WikiAssetMetadataParentDigestSQL("metadata_parent")
		if err != nil {
			return "", err
		}
		var digest string
		err = db.Raw("SELECT "+expression+" FROM wiki_pages metadata_parent WHERE id=? AND tenant_id=? "+
			"AND knowledge_base_id=? AND deleted_at IS NULL", id, tenant, kb).Row().Scan(&digest)
		return digest, err
	}
	row, err := WikiAssetMetadataPhysicalDigest(db, "page", id, tenant, kb)
	if err != nil {
		return "", err
	}
	var seals []struct{ PageSHA256, DependencySHA256, SourceVersions string }
	if err := db.Raw("SELECT page_sha256,dependency_sha256,source_versions FROM wiki_mcp_provenance "+
		"WHERE page_id=? AND tenant_id=? AND knowledge_base_id=? "+
		"AND length(CAST(source_versions AS BLOB)) BETWEEN 1 AND 262144 "+
		"AND length(page_sha256)=64 AND length(dependency_sha256)=64 LIMIT 2", id, tenant, kb).Scan(&seals).Error; err != nil {
		return "", err
	}
	if len(seals) != 1 {
		return "", ErrAssetNotVisible
	}
	encoded, err := json.Marshal([]string{
		"wiki-asset-parent-dependency/v1", row, seals[0].PageSHA256,
		seals[0].DependencySHA256, seals[0].SourceVersions,
	})
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), nil
}

// Existing JSON1 and native BLOB/type operators only. Missing capability is an
// operational failure, never installation or permission to use Go-only rows.
func WikiAssetMetadataSQLiteReady(db *gorm.DB) (bool, error) {
	if err := db.Statement.Context.Err(); err != nil {
		return false, err
	}
	if db.Name() != "sqlite" {
		return false, nil
	}
	db = db.Session(&gorm.Session{NewDB: true})
	var ready bool
	if err := db.Raw(`SELECT json_valid('{"a":1}')=1 AND json_type('{"a":1}')='object'
 AND json_extract('{"a":1}','$.a')=1 AND typeof(x'')='blob' AND hex(CAST('' AS BLOB))=''
 AND (SELECT count(*) FROM json_each('[1,2]'))=2`).Scan(&ready).Error; err != nil {
		return false, err
	}
	if !ready {
		return false, nil
	}
	var columns []struct{ Name string }
	if err := db.Raw("PRAGMA table_info(wiki_pages)").Scan(&columns).Error; err != nil {
		return false, err
	}
	if len(columns) != len(wikiAssetMetadataColumns) {
		return false, nil
	}
	known := map[string]bool{}
	for _, column := range wikiAssetMetadataColumns {
		known[column] = true
	}
	for _, column := range columns {
		if !known[column.Name] {
			return false, nil
		}
		delete(known, column.Name)
	}
	return len(known) == 0, nil
}
