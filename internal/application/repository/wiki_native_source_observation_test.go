package repository

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Comparison-format tests only. These records are NOT production proofs and
// cannot exercise observeSource without its actual original verifier/owner.
func TestWikiNativeSourceDriftComparisonIsBoundedAndExact(t *testing.T) {
	makeInput := func() (*types.WikiPage, *wikiGenerationProof) {
		return &types.WikiPage{ID: "page", TenantID: 1, KnowledgeBaseID: "kb"}, &wikiGenerationProof{
			Tenant: 1, KB: "kb", Sources: map[string]string{"source": strings.Repeat("a", 64)},
			SourceAliases: map[string]string{}, Epochs: map[string]string{"source": strings.Repeat("b", 64)},
			InputStamps: map[string]string{"source": strings.Repeat("c", 64)},
		}
	}
	page, proof := makeInput()
	baseline, err := wikiNativeSourceDriftStamp(page, proof)
	require.NoError(t, err)
	for _, mode := range []string{"tenant", "kb", "page", "version", "epoch", "input_stamp", "alias"} {
		t.Run("different_"+mode, func(t *testing.T) {
			page, proof := makeInput()
			switch mode {
			case "tenant":
				page.TenantID, proof.Tenant = 2, 2
			case "kb":
				page.KnowledgeBaseID, proof.KB = "other", "other"
			case "page":
				page.ID = "other"
			case "version":
				proof.Sources["source"] = strings.Repeat("d", 64)
			case "epoch":
				proof.Epochs["source"] = strings.Repeat("d", 64)
			case "input_stamp":
				proof.InputStamps["source"] = strings.Repeat("d", 64)
			case "alias":
				proof.SourceAliases["source"] = strings.Repeat("d", 64)
			}
			stamp, err := wikiNativeSourceDriftStamp(page, proof)
			require.NoError(t, err)
			require.NotEqual(t, baseline, stamp)
		})
	}
	for _, mode := range []string{"nil_page", "nil_proof", "wrong_tenant", "wrong_kb", "empty", "manual", "oversize_id", "invalid_hash", "missing_epoch", "wrong_epoch_key", "wrong_stamp_key", "unknown_alias", "empty_alias", "oversize_count"} {
		t.Run("refuse_"+mode, func(t *testing.T) {
			page, proof := makeInput()
			switch mode {
			case "nil_page":
				page = nil
			case "nil_proof":
				proof = nil
			case "wrong_tenant":
				proof.Tenant++
			case "wrong_kb":
				proof.KB = "other"
			case "empty":
				proof.Sources = nil
			case "manual":
				proof.Sources = map[string]string{wikiManualProofKey: strings.Repeat("a", 64)}
			case "oversize_id":
				page.ID = strings.Repeat("x", 37)
			case "invalid_hash":
				proof.Sources["source"] = strings.Repeat("g", 64)
			case "missing_epoch":
				proof.Epochs = nil
			case "wrong_epoch_key":
				proof.Epochs = map[string]string{"other": strings.Repeat("b", 64)}
			case "wrong_stamp_key":
				proof.InputStamps = map[string]string{"other": strings.Repeat("c", 64)}
			case "unknown_alias":
				proof.SourceAliases["other"] = strings.Repeat("d", 64)
			case "empty_alias":
				proof.SourceAliases["source"] = ""
			case "oversize_count":
				for i := 0; i < 2048; i++ {
					id := fmt.Sprintf("source-%d", i)
					proof.Sources[id], proof.Epochs[id], proof.InputStamps[id] = strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
				}
			}
			_, err := wikiNativeSourceDriftStamp(page, proof)
			require.ErrorIs(t, err, types.ErrAssetNotVisible)
		})
	}
	t.Run("maximum_and_map_order", func(t *testing.T) {
		page, proof := makeInput()
		for i := 0; i < 2047; i++ {
			id := fmt.Sprintf("source-%d", i)
			proof.Sources[id], proof.Epochs[id], proof.InputStamps[id] = strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
		}
		first, err := wikiNativeSourceDriftStamp(page, proof)
		require.NoError(t, err)
		for i := 0; i < 8; i++ {
			next, err := wikiNativeSourceDriftStamp(page, proof)
			require.NoError(t, err)
			require.Equal(t, first, next)
		}
	})
}

// Test-only fixed negative orchestration. The caller cannot supply a source
// verifier, proof, approval or query factory. Every observation edge calls the
// real original-context verifier on the actual operation-owned transaction.
func CheckSelectedWikiSourceObservationForTest(query *gorm.DB, page *types.WikiPage, mode string) error {
	v, err := newWikiSelectedBrowserSourceVerifier(query, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	observed, err := v.observeSource(query, page)
	if err != nil {
		return err
	}
	switch mode {
	case "current":
	case "content":
		err = query.Exec("UPDATE chunks SET content=content || '_UNSEALED_CHANGE' WHERE knowledge_id=? AND tenant_id=? AND knowledge_base_id=?", "browser-current-b", page.TenantID, page.KnowledgeBaseID).Error
	case "revoked":
		err = query.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id=? AND tenant_id=? AND knowledge_base_id=?", "browser-b-source", page.TenantID, page.KnowledgeBaseID).Error
	case "wrong_row":
		copy := *page
		copy.ID = "foreign-page"
		return v.recheckSource(query, &copy, observed)
	case "expired":
		v.owner.active.Store(false)
		defer v.owner.active.Store(true)
	case "foreign_owner":
		observed.owner = &wikiSQLiteSnapshot{}
	default:
		return types.ErrAssetNotVisible
	}
	if err != nil {
		return err
	}
	return v.recheckSource(query, page, observed)
}
