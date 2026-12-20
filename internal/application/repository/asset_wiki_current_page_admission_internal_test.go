package repository

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiSelectedSealClosureStrictBounds(t *testing.T) {
	hash := strings.Repeat("a", 64)
	valid := `{"b":"` + hash + `"}`
	ids, err := wikiSelectedSealSources(valid)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"b": true}, ids)
	for _, raw := range []string{
		`{}`, `null`, `[]`, valid + ` {}`, `{"b":null}`, `{"b":17}`, `{"b":"short"}`,
		`{"b":"` + hash + `","b":"` + hash + `"}`, `{"b":"` + hash + `","\u0062":"` + hash + `"}`,
		`{"":"` + hash + `"}`, `{"` + strings.Repeat("x", 37) + `":"` + hash + `"}`,
		strings.Repeat(" ", 256<<10) + valid, string([]byte{'{', '"', 255, '"', ':', '"', 'a', '"', '}'}),
	} {
		ids, err := wikiSelectedSealSources(raw)
		require.Error(t, err)
		require.Nil(t, ids, "a failed parse never returns an accepted prefix")
	}
	closure := map[string]string{}
	for i := range 2048 {
		closure[fmt.Sprintf("source-%04d", i)] = hash
	}
	raw, err := json.Marshal(closure)
	require.NoError(t, err)
	ids, err = wikiSelectedSealSources(string(raw))
	require.NoError(t, err)
	require.Len(t, ids, 2048)
	closure["overflow"] = hash
	raw, err = json.Marshal(closure)
	require.NoError(t, err)
	ids, err = wikiSelectedSealSources(string(raw))
	require.Error(t, err)
	require.Nil(t, ids)
}

func TestWikiSelectedCurrentProofMatchesExactSealedSubset(t *testing.T) {
	captured := &wikiGenerationProof{
		Tenant: 1, KB: "kb", Sources: map[string]string{"b": "b", "c": "unrelated"},
		SelectedSources: map[string]bool{"b": true, "c": true}, SourceAliases: map[string]string{"b": "alias", "c": "other"},
		Epochs: map[string]string{"b": "epoch", "c": "other"}, InputStamps: map[string]string{"b": "stamp", "c": "other"},
	}
	makeFresh := func() *wikiGenerationProof {
		return &wikiGenerationProof{
			Tenant: 1, KB: "kb", Sources: map[string]string{"b": "b"},
			SelectedSources: map[string]bool{"b": true}, SourceAliases: map[string]string{"b": "alias"}, Epochs: map[string]string{"b": "epoch"}, InputStamps: map[string]string{"b": "stamp"},
		}
	}
	ids := map[string]bool{"b": true}
	require.True(t, wikiSelectedSubsetEqual(captured, makeFresh(), ids), "unrelated eligible C is not silently made B's producer")
	for _, mutate := range []func(*wikiGenerationProof){
		func(p *wikiGenerationProof) { p.Tenant = 99 }, func(p *wikiGenerationProof) { p.KB = "other" },
		func(p *wikiGenerationProof) { p.Sources["unknown"] = "x" }, func(p *wikiGenerationProof) { p.Epochs["unknown"] = "x" },
		func(p *wikiGenerationProof) { p.InputStamps["unknown"] = "x" }, func(p *wikiGenerationProof) { p.SourceAliases["unknown"] = "x" },
		func(p *wikiGenerationProof) { delete(p.SourceAliases, "b") }, func(p *wikiGenerationProof) { p.SourceAliases["b"] = "" },
		func(p *wikiGenerationProof) { p.Epochs["b"] = "changed" }, func(p *wikiGenerationProof) { p.InputStamps["b"] = "changed" },
	} {
		fresh := makeFresh()
		mutate(fresh)
		require.False(t, wikiSelectedSubsetEqual(captured, fresh, ids))
	}
}
