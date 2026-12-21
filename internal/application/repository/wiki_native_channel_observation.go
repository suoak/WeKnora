package repository

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

const wikiNativeChannelRowLimit = 256 << 10

// SQLite octet_length/header transport is restricted to an unshadowed builtin
// under the UTF8 database encoding. Unsupported profiles fail closed; this is
// a transport refusal, not source or publication authority.
var errWikiNativeChannelSQLiteProfile = errors.New("Wiki native channel SQLite UTF8 octet_length profile unavailable")

// wikiNativeChannelSQLiteRows runs one read-only metadata query and retains
// both iteration and close errors. It never mutates database pragmas.
func wikiNativeChannelSQLiteRows(db *gorm.DB, query string, read func(*sql.Rows) error) (err error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return types.ErrAssetNotVisible
	}
	if ctxErr := db.Statement.Context.Err(); ctxErr != nil {
		return ctxErr
	}
	rows, err := db.Raw(query).Rows()
	if err != nil {
		return err
	}
	if rows == nil {
		return fmt.Errorf("%w: metadata rows unavailable", errWikiNativeChannelSQLiteProfile)
	}
	defer func() {
		closeErr := rows.Close()
		rowErr := rows.Err()
		if closeErr != nil || rowErr != nil {
			err = errors.Join(err, closeErr, rowErr)
		}
	}()
	return read(rows)
}

func wikiNativeChannelSQLiteRequireEncoding(db *gorm.DB) error {
	return wikiNativeChannelSQLiteRows(db, "PRAGMA encoding", func(rows *sql.Rows) error {
		if !rows.Next() {
			if rowErr := rows.Err(); rowErr != nil {
				return rowErr
			}
			return fmt.Errorf("%w: encoding missing", errWikiNativeChannelSQLiteProfile)
		}
		var encoding string
		if err := rows.Scan(&encoding); err != nil {
			return err
		}
		if rows.Next() {
			return fmt.Errorf("%w: encoding ambiguous", errWikiNativeChannelSQLiteProfile)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if encoding != "UTF-8" {
			return fmt.Errorf("%w: encoding %q", errWikiNativeChannelSQLiteProfile, encoding)
		}
		return nil
	})
}

func wikiNativeChannelSQLiteRequireOctetLength(db *gorm.DB) error {
	const query = "SELECT name,builtin,type,enc,narg,flags FROM pragma_function_list WHERE name='octet_length'"
	return wikiNativeChannelSQLiteRows(db, query, func(rows *sql.Rows) error {
		matched := 0
		for rows.Next() {
			matched++
			var name, typ, enc string
			var builtin, narg, flags int64
			if err := rows.Scan(&name, &builtin, &typ, &enc, &narg, &flags); err != nil {
				return err
			}
			// Only the pinned immutable builtin scalar UTF8 one-argument profile
			// is accepted; an application function shadowing it is refused.
			if matched != 1 || name != "octet_length" || builtin != 1 || typ != "s" ||
				enc != "utf8" || narg != 1 || flags != 0x200800 {
				return fmt.Errorf("%w: unexpected octet_length metadata", errWikiNativeChannelSQLiteProfile)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if matched != 1 {
			return fmt.Errorf("%w: octet_length builtin missing", errWikiNativeChannelSQLiteProfile)
		}
		return nil
	})
}

func (t *wikiNativeChannelTransport) checkSQLiteProfile(db *gorm.DB) error {
	if t != nil && t.budgetDB != nil {
		if err := types.ReserveWikiMetadataSourceBytes(t.budgetDB, 0); err != nil {
			return err
		}
	}
	if err := wikiNativeChannelSQLiteRequireEncoding(db); err != nil {
		return err
	}
	return wikiNativeChannelSQLiteRequireOctetLength(db)
}

// Private comparison data only, never a publication receipt/source grant. The
// original verifier runs at both edges, independently of this tuple digest.
// No public caller, final output lease or released-root composition exists.
type wikiNativeChannelObservation struct {
	owner *wikiSQLiteSnapshot
	page  string
	stamp [sha256.Size]byte
}

func (v *wikiSelectedBrowserSourceVerifier) observeChannels(
	work *gorm.DB,
	page *types.WikiPage,
) (observed *wikiNativeChannelObservation, readErr error) {
	// The original-context bridge propagates cancellation asynchronously. Keep
	// the operation's cancellation even when a canceled authority check or a
	// concurrent dependency failure reaches this boundary first.
	if work != nil && work.Statement != nil && work.Statement.Context != nil {
		defer func() {
			if err := work.Statement.Context.Err(); err != nil {
				observed = nil
				readErr = errors.Join(readErr, err)
			}
		}()
	}
	db, release, err := v.originalDB(work)
	if err != nil {
		return nil, err
	}
	defer release()
	if page == nil || page.TenantID != v.tenant || page.KnowledgeBaseID != v.kb || page.DeletedAt.Valid {
		return nil, types.ErrAssetNotVisible
	}
	if err := types.CheckPrivateKBRead(db, "", v.kb); err != nil {
		return nil, err
	}
	_, sources, err := readWikiMetadataSeal(db, work, page)
	if err != nil {
		return nil, err
	}
	transport := &wikiNativeChannelTransport{budgetDB: work}
	// Private bounded transport is not source authority. Refuse unsupported
	// channel protocols before their ordinary readers can hydrate configs; no
	// observation is returned unless actual source proof later succeeds twice.
	initial, err := transport.bindings(db, v.tenant, v.kb, sources)
	if err != nil {
		return nil, err
	}
	before, err := v.proof(work, page)
	if err != nil {
		return nil, err
	}
	beforeStamp, err := wikiNativeSourceDriftStamp(page, before)
	if err != nil {
		return nil, err
	}
	first, err := transport.bindings(db, v.tenant, v.kb, before.Sources)
	if err != nil {
		return nil, err
	}
	after, err := v.proof(work, page)
	if err != nil {
		return nil, err
	}
	afterStamp, err := wikiNativeSourceDriftStamp(page, after)
	if err != nil {
		return nil, err
	}
	last, err := transport.bindings(db, v.tenant, v.kb, after.Sources)
	if err != nil {
		return nil, err
	}
	if initial != first || first != last || beforeStamp != afterStamp {
		return nil, ErrWikiMCPInputsChanged
	}
	if !v.owner.executes(work.Statement.Context, work) || !v.owner.authority.Matches(v.owner.originalContext) {
		return nil, types.ErrAssetNotVisible
	}
	if err := db.Statement.Context.Err(); err != nil {
		return nil, err
	}
	h := sha256.New()
	_, _ = h.Write(beforeStamp[:])
	_, _ = h.Write(first[:])
	observed = &wikiNativeChannelObservation{owner: v.owner, page: page.ID}
	copy(observed.stamp[:], h.Sum(nil))
	return observed, nil
}

func (v *wikiSelectedBrowserSourceVerifier) recheckChannels(work *gorm.DB, page *types.WikiPage, observed *wikiNativeChannelObservation) error {
	if v == nil || observed == nil || observed.owner == nil || v.owner != observed.owner || page == nil || page.ID != observed.page {
		return types.ErrAssetNotVisible
	}
	current, err := v.observeChannels(work, page)
	if err != nil {
		return err
	}
	if observed.stamp != current.stamp {
		return ErrWikiMCPInputsChanged
	}
	return nil
}

// The per-transport counter additionally bounds backend-only transport tests.
// Real private SQLite observations ALWAYS supply the existing operation DB,
// whose cumulative budget is charged before each hydration, including repeats.
// A nil budgetDB is not an authority/owner and cannot enter observeChannels.
type wikiNativeChannelTransport struct {
	budgetDB *gorm.DB
	charged  int64
}

func (t *wikiNativeChannelTransport) reserve(raw int64) error {
	if t == nil || raw < 0 || raw > wikiNativeChannelRowLimit || raw > (16<<20)-t.charged {
		return &types.WikiMetadataReadBudgetError{}
	}
	if t.budgetDB != nil {
		if err := types.ReserveWikiMetadataSourceBytes(t.budgetDB, raw); err != nil {
			return err
		}
	}
	t.charged += raw
	return nil
}

type wikiNativeChannelTuple struct {
	present bool
	stamp   [sha256.Size]byte
	values  map[string][]byte
}

// Closed table/column recipes. SQL NULL, empty, TEXT/BLOB and all scalar bytes
// remain distinct in the hash; driver bytes are never normalized via JSON.
func wikiNativeChannelColumns(kind string) (string, []string, string, error) {
	switch kind {
	case "knowledge":
		return "knowledges", []string{"id", "tenant_id", "knowledge_base_id", "channel", "metadata", "parse_status", "enable_status", "deleted_at"}, "id", nil
	case "resource":
		return "feishu_legacy_resources", []string{"id", "tenant_id", "knowledge_base_id", "knowledge_id", "data_source_id", "external_id", "state", "active_attempt", "current_attempt", "generation", "source_revision", "updated_at"}, "knowledge_id", nil
	case "datasource":
		return "data_sources", []string{"id", "tenant_id", "knowledge_base_id", "type", "status", "legacy_access_state", "config", "owner_user_id", "deleted_at"}, "id", nil
	default:
		return "", nil, "", types.ErrAssetNotVisible
	}
}

func (t *wikiNativeChannelTransport) tuple(db *gorm.DB, kind, id string, tenant uint64, kb string) (returned *wikiNativeChannelTuple, readErr error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || tenant == 0 ||
		!wikiNativeObservationID(id) || !wikiNativeObservationID(kb) {
		return nil, types.ErrAssetNotVisible
	}
	if db.Error != nil {
		return nil, db.Error
	}
	if err := db.Statement.Context.Err(); err != nil {
		return nil, err
	}
	table, columns, key, err := wikiNativeChannelColumns(kind)
	if err != nil {
		return nil, err
	}
	dialect := db.Name()
	if dialect != "sqlite" && dialect != "postgres" {
		return nil, types.ErrAssetNotVisible
	}
	var sizes, selects []string
	for _, name := range columns {
		column := `"` + name + `"`
		switch dialect {
		case "sqlite":
			// octet_length consumes the column directly so SQLite's
			// OPFLAG_BYTELENARG fast path refuses oversized overflow payloads
			// without materializing them; CAST for the hash is unchanged.
			sizes = append(sizes, "COALESCE(octet_length("+column+"),0)")
			selects = append(selects, "typeof("+column+")", "CAST("+column+" AS BLOB)")
		case "postgres":
			sizes = append(sizes, "COALESCE(octet_length(convert_to("+column+"::text,'UTF8')),0)")
			selects = append(selects, "CASE WHEN "+column+" IS NULL THEN 'null' ELSE pg_typeof("+column+")::text END", "convert_to("+column+"::text,'UTF8')")
		}
	}
	if dialect == "sqlite" {
		if err := t.checkSQLiteProfile(db); err != nil {
			return nil, err
		}
	}
	size := strings.Join(sizes, "+")
	where := key + "=? AND tenant_id=? AND knowledge_base_id=?"
	var header struct{ Count, Raw int64 }
	if err := db.Raw("SELECT count(*) AS count,COALESCE(sum(raw),0) AS raw FROM (SELECT "+size+" AS raw FROM "+table+" WHERE "+where+" LIMIT 2) channel_header", id, tenant, kb).Scan(&header).Error; err != nil {
		return nil, err
	}
	if header.Count > 1 || header.Count < 0 {
		return nil, types.ErrAssetNotVisible
	}
	if err := t.reserve(header.Raw); err != nil {
		return nil, err
	}
	h := sha256.New()
	wikiNativeObservationField(h, kind)
	wikiNativeObservationField(h, id)
	result := &wikiNativeChannelTuple{values: map[string][]byte{}}
	if header.Count == 0 {
		copy(result.stamp[:], h.Sum(nil))
		return result, nil
	}
	// Same-query length binding refuses growth before any row bytes enter Go.
	rows, err := db.Raw("SELECT "+strings.Join(selects, ",")+" FROM "+table+" WHERE "+where+" AND ("+size+")=? LIMIT 2", id, tenant, kb, header.Raw).Rows()
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, fmt.Errorf("Wiki channel transport unavailable")
	}
	defer func() {
		// Close on EVERY exit and retain all errors exposed by database/sql.
		// Next may already have auto-closed rows; Err is necessary to retain
		// its visible close/iteration failure when a later Close returns nil.
		// A driver close error hidden by database/sql behind a prior non-EOF
		// row error is not available through this API and cannot be invented.
		closeErr := rows.Close()
		rowErr := rows.Err()
		if closeErr != nil || rowErr != nil {
			readErr = errors.Join(readErr, closeErr, rowErr)
		}
		if readErr != nil {
			returned = nil // never expose comparison data beside cleanup failure
		}
	}()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrWikiMCPInputsChanged
	}
	typesOf := make([]string, len(columns))
	values := make([][]byte, len(columns))
	dest := make([]any, 0, len(columns)*2)
	for i := range columns {
		dest = append(dest, &typesOf[i], &values[i])
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	var actual int64
	for i, name := range columns {
		actual += int64(len(values[i]))
		if actual > header.Raw || len(typesOf[i]) > 64 {
			return nil, ErrWikiMCPInputsChanged
		}
		wikiNativeObservationField(h, name)
		wikiNativeObservationField(h, typesOf[i])
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(values[i])))
		_, _ = h.Write(length[:])
		_, _ = h.Write(values[i])
		result.values[name] = values[i]
	}
	if actual != header.Raw || rows.Next() {
		return nil, ErrWikiMCPInputsChanged
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result.present = true
	copy(result.stamp[:], h.Sum(nil))
	return result, nil
}

func (t *wikiNativeChannelTransport) bindings(db *gorm.DB, tenant uint64, kb string, sources map[string]string) ([sha256.Size]byte, error) {
	var empty [sha256.Size]byte
	if len(sources) == 0 || len(sources) > 2048 {
		return empty, types.ErrAssetNotVisible
	}
	ids := map[string]bool{}
	for id := range sources {
		if !wikiNativeObservationID(id) {
			return empty, types.ErrAssetNotVisible
		}
		ids[id] = true
	}
	h := sha256.New()
	for _, id := range wikiSelectionIDs(ids) {
		knowledge, err := t.tuple(db, "knowledge", id, tenant, kb)
		if err != nil {
			return empty, err
		}
		if !knowledge.present {
			return empty, types.ErrAssetNotVisible
		}
		_, _ = h.Write(knowledge.stamp[:])
		channel := string(knowledge.values["channel"])
		// Connector config hydration and personal/live publication protocols
		// need their own bounded readers and remain unsupported here. Current
		// scope is local/managed Feishu only; ordinary/global policy is unchanged.
		managed := channel == "feishu" || channel == "feishu_drive" || channel == "lark" || channel == "lark_drive"
		local := channel == "" || channel == types.ChannelWeb || channel == types.ChannelAPI || channel == types.ChannelBrowserExtension
		if !managed && !local {
			return empty, types.ErrAssetNotVisible
		}
		resource, err := t.tuple(db, "resource", id, tenant, kb)
		if err != nil {
			return empty, err
		}
		_, _ = h.Write(resource.stamp[:])
		if resource.present != managed {
			return empty, types.ErrAssetNotVisible
		}
		sourceID, err := wikiNativeChannelSourceID(knowledge.values["metadata"], managed || !local)
		if err != nil {
			return empty, err
		}
		if managed && (string(resource.values["data_source_id"]) != sourceID || len(resource.values["active_attempt"]) == 0) {
			return empty, types.ErrAssetNotVisible
		}
		if sourceID != "" {
			source, err := t.tuple(db, "datasource", sourceID, tenant, kb)
			if err != nil {
				return empty, err
			}
			if !source.present {
				return empty, types.ErrAssetNotVisible
			}
			_, _ = h.Write(source.stamp[:])
		}
	}
	copy(empty[:], h.Sum(nil))
	return empty, nil
}

func wikiNativeChannelSourceID(metadata []byte, required bool) (string, error) {
	if !required && (len(metadata) == 0 || bytes.Equal(bytes.TrimSpace(metadata), []byte("null"))) {
		return "", nil
	}
	if len(metadata) == 0 || len(metadata) > wikiNativeChannelRowLimit {
		return "", types.ErrAssetNotVisible
	}
	d := json.NewDecoder(bytes.NewReader(metadata))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return "", types.ErrAssetNotVisible
	}
	seen := map[string]bool{}
	var id string
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return "", types.ErrAssetNotVisible
		}
		name, ok := key.(string)
		if !ok || len(name) > 256 || seen[name] || len(seen) >= 2048 {
			return "", types.ErrAssetNotVisible
		}
		seen[name] = true
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return "", types.ErrAssetNotVisible
		}
		if name == "datasource_id" {
			if err := json.Unmarshal(value, &id); err != nil || !wikiNativeObservationID(id) {
				return "", types.ErrAssetNotVisible
			}
		}
	}
	if _, err := d.Token(); err != nil {
		return "", types.ErrAssetNotVisible
	}
	if _, err := d.Token(); err != io.EOF || required && id == "" {
		return "", types.ErrAssetNotVisible
	}
	return id, nil
}
