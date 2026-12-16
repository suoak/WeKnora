package repository

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"sort"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Deny-only, private source-drift evidence. This is not an ordinary page proof,
// metadata approval, physical membership record, channel publication receipt,
// or reusable source-read capability. It cannot admit a page or build SQL.
// Each edge executes the actual original-context verifier without a prior-proof
// cache. In particular, a matching digest never skips a current channel check.
// This first stage is confined to one live snapshot owner; released-root fresh
// proof and cross-frame cumulative accounting are not implemented here.
type wikiNativeSourceObservation struct {
	owner *wikiSQLiteSnapshot
	page  string
	stamp [sha256.Size]byte
}

func (v *wikiSelectedBrowserSourceVerifier) observeSource(work *gorm.DB, page *types.WikiPage) (*wikiNativeSourceObservation, error) {
	proof, err := v.proof(work, page)
	if err != nil {
		return nil, err
	}
	stamp, err := wikiNativeSourceDriftStamp(page, proof)
	if err != nil {
		return nil, err
	}
	return &wikiNativeSourceObservation{owner: v.owner, page: page.ID, stamp: stamp}, nil
}

func (v *wikiSelectedBrowserSourceVerifier) recheckSource(work *gorm.DB, page *types.WikiPage, observed *wikiNativeSourceObservation) error {
	if v == nil || observed == nil || observed.owner == nil || v.owner != observed.owner || page == nil || page.ID != observed.page {
		return types.ErrAssetNotVisible
	}
	// proof independently rechecks the exact active owner/pool/current authority,
	// original source policy, full producer closure, current channel publication,
	// content, epochs and seal. Never substitute the observation for this call.
	proof, err := v.proof(work, page)
	if err != nil {
		return err
	}
	stamp, err := wikiNativeSourceDriftStamp(page, proof)
	if err != nil {
		return err
	}
	if stamp != observed.stamp {
		return ErrWikiMCPInputsChanged
	}
	return nil
}

// A streaming, fixed-schema comparison digest of already verified source data.
// No JSON serialization or copy of a mutex-bearing proof. All variable inputs
// are bounded before sorting/writing; at most 2048 IDs are allocated. No map,
// proof pointer, callback, context or protected DB handle escapes in the result.
// This digest deliberately does not claim to replace physical row/seal or
// navigation equality, which the later full membership stage must also prove.
func wikiNativeSourceDriftStamp(page *types.WikiPage, proof *wikiGenerationProof) ([sha256.Size]byte, error) {
	var empty [sha256.Size]byte
	if page == nil || proof == nil || page.TenantID == 0 || page.TenantID != proof.Tenant ||
		page.KnowledgeBaseID != proof.KB || !wikiNativeObservationID(page.ID) || !wikiNativeObservationID(proof.KB) ||
		len(proof.Sources) == 0 || len(proof.Sources) > 2048 || len(proof.SourceAliases) > len(proof.Sources) ||
		len(proof.Epochs) != len(proof.Sources) || len(proof.InputStamps) != len(proof.Sources) {
		return empty, types.ErrAssetNotVisible
	}
	// Manual authority is a separate unsupported Web protocol here. It must not
	// be converted into an empty or generated source observation.
	ids := make([]string, 0, len(proof.Sources))
	for id, version := range proof.Sources {
		if !wikiNativeObservationID(id) || !wikiNativeObservationHash(version) ||
			!wikiNativeObservationHash(proof.Epochs[id]) || !wikiNativeObservationHash(proof.InputStamps[id]) {
			return empty, types.ErrAssetNotVisible
		}
		ids = append(ids, id)
	}
	for id, alias := range proof.SourceAliases {
		if proof.Sources[id] == "" || !wikiNativeObservationHash(alias) {
			return empty, types.ErrAssetNotVisible
		}
	}
	sort.Strings(ids)
	h := sha256.New()
	_, _ = h.Write([]byte("wiki-native-source-drift-v1"))
	var tenant [8]byte
	binary.BigEndian.PutUint64(tenant[:], proof.Tenant)
	_, _ = h.Write(tenant[:])
	wikiNativeObservationField(h, proof.KB)
	wikiNativeObservationField(h, page.ID)
	for _, id := range ids {
		wikiNativeObservationField(h, id)
		wikiNativeObservationField(h, proof.Sources[id])
		wikiNativeObservationField(h, proof.SourceAliases[id])
		wikiNativeObservationField(h, proof.Epochs[id])
		wikiNativeObservationField(h, proof.InputStamps[id])
	}
	copy(empty[:], h.Sum(nil))
	return empty, nil
}

func wikiNativeObservationField(h hash.Hash, value string) {
	var size [2]byte
	binary.BigEndian.PutUint16(size[:], uint16(len(value)))
	_, _ = h.Write(size[:])
	_, _ = h.Write([]byte(value))
}

func wikiNativeObservationID(id string) bool {
	if len(id) == 0 || len(id) > 36 || id == wikiManualProofKey {
		return false
	}
	for _, b := range []byte(id) {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

func wikiNativeObservationHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, b := range []byte(value) {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}
