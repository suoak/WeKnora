package types

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	if err := db.Raw("SELECT "+strings.Join(selects, ",")+" FROM "+table+" metadata_row "+
		"WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", id, tenant, kb).
		Row().Scan(values...); err != nil {
		return nil, err
	}
	return cells, nil
}

func wikiSQLiteCellsHash(cells []wikiSQLiteCell) (string, error) {
	encoded, err := json.Marshal(cells)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), nil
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
