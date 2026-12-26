package businessdata

import (
	"database/sql"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"time"
)

type pgCatalogCost struct {
	rows          sql.NullInt64
	primary       string
	indexes       string
	version       int64
	sourceVersion int64
	verifiedAt    sql.NullTime
	source        string
	estimateKind  string
}

type pgCatalogIndex struct {
	Name    string   `json:"name"`
	Unique  bool     `json:"unique"`
	Columns []string `json:"columns"`
}

// applyPGCatalogCost never infers a primary/index key from stable sorting.
// A catalog generation change invalidates the complete cost snapshot; absent
// verification keeps estimates unknown and every compiler cost check intact.
func applyPGCatalogCost(table *Table, cost pgCatalogCost, version, sourceVersion int64) bool {
	table.EstimatedRows, table.PrimaryKey, table.Indexes = 0, nil, nil
	if cost.version != version || cost.version < 1 || cost.sourceVersion != sourceVersion ||
		cost.sourceVersion < 1 || !cost.verifiedAt.Valid {
		return true
	}
	if (cost.rows.Valid && (cost.rows.Int64 < 0 || cost.estimateKind != "approximate")) ||
		(!cost.rows.Valid && cost.estimateKind != "") || cost.source != "mysql_information_schema" ||
		cost.verifiedAt.Time.After(time.Now()) || len(cost.indexes) > 65536 {
		return false
	}
	primary, ok := parseStableSortKey(cost.primary)
	if !ok || (len(primary) > 0 && !slices.Equal(primary, table.StableSortKey)) {
		return false
	}
	var indexes []pgCatalogIndex
	if _, err := parseStrictJSON([]byte(cost.indexes)); err != nil {
		return false
	}
	decoder := json.NewDecoder(strings.NewReader(cost.indexes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&indexes); err != nil || indexes == nil || len(indexes) > 64 {
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return false
	}
	names := make(map[string]bool)
	primaryVerified := len(primary) == 0
	for _, index := range indexes {
		if index.Name == "" || len(index.Name) > 64 || containsControl(index.Name) || names[index.Name] ||
			len(index.Columns) == 0 || len(index.Columns) > 8 {
			return false
		}
		names[index.Name] = true
		fields := make(map[string]bool)
		for _, column := range index.Columns {
			if !IsValidIdentifier(column) || fields[column] {
				return false
			}
			if _, exists := table.Field(column); !exists {
				return false
			}
			fields[column] = true
		}
		if index.Name == "PRIMARY" {
			if !index.Unique || !slices.Equal(index.Columns, primary) {
				return false
			}
			primaryVerified = true
		}
		table.Indexes = append(table.Indexes, Index{
			Name: index.Name, Unique: index.Unique, Columns: append([]string(nil), index.Columns...),
		})
	}
	if !primaryVerified {
		return false
	}
	for _, column := range primary {
		field, exists := table.Field(column)
		if !exists || field.Nullable {
			return false
		}
	}
	// The compiler's legacy zero remains conservative unknown. Persistence uses
	// SQL NULL for missing estimates and retains approximate provenance/time;
	// a real metadata estimate of zero is never presented as COUNT(*) evidence.
	if cost.rows.Valid {
		table.EstimatedRows = cost.rows.Int64
	}
	table.PrimaryKey = primary
	return true
}
