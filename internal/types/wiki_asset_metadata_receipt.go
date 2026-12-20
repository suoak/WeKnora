package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"
)

const WikiAssetMetadataProtocol = "wiki-asset-fresh-metadata/v1"

// WikiAssetMetadataReceipt is body-free persisted evidence. Its fields never
// select SQL expressions, grant caller rights or establish freshness by merely
// existing. Only the private source-only issuer may construct ledger rows.
type WikiAssetMetadataReceipt struct {
	Protocol         string            `json:"protocol"`
	Tenant           string            `json:"tenant_id"`
	KB               string            `json:"knowledge_base_id"`
	Page             string            `json:"page_id"`
	Version          int               `json:"version"`
	RowSHA256        string            `json:"row_sha256"`
	GoSHA256         string            `json:"go_sha256"`
	SealSHA256       string            `json:"seal_sha256"`
	DependencySHA256 string            `json:"dependency_sha256"`
	SourceVersions   map[string]string `json:"source_versions"`
	// Fixed tuples: tenant decimal, KB ID, generation decimal, incarnation.
	SourceEpochs    map[string][4]string          `json:"source_epochs"`
	Navigation      []WikiAssetMetadataNavigation `json:"navigation"`
	HoldSHA256      string                        `json:"hold_sha256"`
	InputSHA256     string                        `json:"input_sha256"`
	ImmutableSHA256 string                        `json:"immutable_sha256"`
	OriginReceipt   string                        `json:"origin_receipt"`
	PreviousReceipt string                        `json:"previous_receipt"`
	TransferDepth   int                           `json:"transfer_depth"`
}

// Bookkeeping history is deliberately bounded. Crossing this ceiling requires
// a new independently parsed source reconstruction; maintenance never becomes
// an unbounded historical authorization walk.
const WikiAssetMetadataMaxTransfers = 32

type WikiAssetMetadataNavigation struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

func wikiMetadataHex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// ParseWikiAssetMetadataReceipt rejects unknown fields/types and unbounded or
// ambiguous dependency sets. A valid syntax alone confers no read authority.
func ParseWikiAssetMetadataReceipt(payload []byte) (*WikiAssetMetadataReceipt, error) {
	if len(payload) == 0 || len(payload) > 256<<10 {
		return nil, ErrAssetNotVisible
	}
	if err := wikiMetadataUniqueJSON(payload); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || len(fields) != 18 {
		return nil, ErrAssetNotVisible
	}
	d := json.NewDecoder(bytes.NewReader(payload))
	d.DisallowUnknownFields()
	var r WikiAssetMetadataReceipt
	if err := d.Decode(&r); err != nil {
		return nil, ErrAssetNotVisible
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, ErrAssetNotVisible
	}
	tenant, err := strconv.ParseUint(r.Tenant, 10, 64)
	if err != nil || tenant == 0 || strconv.FormatUint(tenant, 10) != r.Tenant || r.Protocol != WikiAssetMetadataProtocol ||
		r.KB == "" || len(r.KB) > 36 || r.Page == "" || len(r.Page) > 36 || r.Version < 1 ||
		len(r.SourceVersions) == 0 || len(r.SourceVersions) > 2048 || len(r.SourceEpochs) != len(r.SourceVersions) ||
		r.Navigation == nil || len(r.Navigation) > 64 {
		return nil, ErrAssetNotVisible
	}
	for _, digest := range []string{
		r.RowSHA256, r.GoSHA256, r.SealSHA256, r.DependencySHA256, r.HoldSHA256,
		r.InputSHA256, r.ImmutableSHA256,
	} {
		if !wikiMetadataHex(digest) {
			return nil, ErrAssetNotVisible
		}
	}
	if r.TransferDepth < 0 || r.TransferDepth > WikiAssetMetadataMaxTransfers ||
		(r.TransferDepth == 0 && (r.OriginReceipt != "" || r.PreviousReceipt != "")) ||
		(r.TransferDepth > 0 && (!wikiMetadataHex(r.OriginReceipt) || !wikiMetadataHex(r.PreviousReceipt))) {
		return nil, ErrAssetNotVisible
	}
	for id, version := range r.SourceVersions {
		epoch, ok := r.SourceEpochs[id]
		generation, err := strconv.ParseUint(epoch[2], 10, 64)
		if id == "" || len(id) > 36 || !wikiMetadataHex(version) || !ok || epoch[0] != r.Tenant || epoch[1] != r.KB ||
			err != nil || generation == 0 || strconv.FormatUint(generation, 10) != epoch[2] || len(epoch[3]) != 32 {
			return nil, ErrAssetNotVisible
		}
		for _, c := range epoch[3] {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return nil, ErrAssetNotVisible
			}
		}
	}
	seen := map[string]bool{}
	for _, binding := range r.Navigation {
		key := binding.Kind + ":" + binding.ID
		if (binding.Kind != "folder" && binding.Kind != "page") || binding.ID == "" || len(binding.ID) > 36 ||
			!wikiMetadataHex(binding.SHA256) || seen[key] {
			return nil, ErrAssetNotVisible
		}
		seen[key] = true
	}
	return &r, nil
}

func wikiMetadataUniqueJSON(payload []byte) error {
	d := json.NewDecoder(bytes.NewReader(payload))
	d.UseNumber()
	nodes := 0
	var value func(int) error
	value = func(depth int) error {
		nodes++
		if depth > 32 || nodes > 32768 {
			return ErrAssetNotVisible
		}
		token, err := d.Token()
		if err != nil {
			return ErrAssetNotVisible
		}
		delim, compound := token.(json.Delim)
		if !compound {
			return nil
		}
		switch delim {
		case '{':
			keys := map[string]bool{}
			for d.More() {
				token, err := d.Token()
				if err != nil {
					return ErrAssetNotVisible
				}
				key, ok := token.(string)
				if !ok || keys[key] {
					return ErrAssetNotVisible
				}
				keys[key] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return ErrAssetNotVisible
		}
		if _, err := d.Token(); err != nil {
			return ErrAssetNotVisible
		}
		return nil
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return ErrAssetNotVisible
	}
	return nil
}

// WikiAssetMetadataGoDigest is independent of driver-supplied read ETags and
// SQL JSONB spelling. No plaintext is stored in the receipt. SQL's separate
// null/type-aware digest remains mandatory for PostgreSQL candidate filtering.
func WikiAssetMetadataGoDigest(p *WikiPage) (string, error) {
	if p == nil {
		return "", ErrAssetNotVisible
	}
	stamp := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000Z") }
	deleted := any(nil)
	if p.DeletedAt.Valid {
		deleted = stamp(p.DeletedAt.Time)
	}
	metadata := any(nil)
	if len(p.PageMetadata) > 0 {
		d := json.NewDecoder(bytes.NewReader(p.PageMetadata))
		d.UseNumber()
		if err := d.Decode(&metadata); err != nil {
			return "", err
		}
		if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
			return "", ErrAssetNotVisible
		}
	}
	values := []any{
		"wiki-asset-typed-row/v1", p.ID, strconv.FormatUint(p.TenantID, 10), p.KnowledgeBaseID,
		p.Slug, p.Title, p.PageType, p.Status, p.Content, p.Summary, p.Aliases, p.ParentSlug, p.FolderID, p.CategoryPath,
		p.WikiPath, p.Depth, p.SortOrder, p.SourceRefs, p.ChunkRefs, p.InLinks, p.OutLinks, metadata, p.Version,
		p.LastEditSource, p.LastEditorID, stamp(p.CreatedAt), stamp(p.UpdatedAt), deleted,
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}
