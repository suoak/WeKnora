package repository

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
)

// Fields are private: request/model structs and ordinary repository writers
// cannot assert that a previous title/alias was parsed as fresh output.
type WikiAssetReconstructionOutput struct {
	parsed, supported             bool
	kind, title, summary, content string
	aliases                       types.StringArray
}

func (o WikiAssetReconstructionOutput) Values() (bool, string, types.StringArray, string, string) {
	return o.supported, o.title, append(types.StringArray{}, o.aliases...), o.summary, o.content
}

func ParseWikiAssetReconstructionOutput(ctx context.Context, answer string) (WikiAssetReconstructionOutput, error) {
	invalid := errors.New("wiki_asset_reconstruction_invalid_output")
	if err := ctx.Err(); err != nil {
		return WikiAssetReconstructionOutput{}, err
	}
	var result struct {
		Supported *bool     `json:"supported"`
		Title     string    `json:"title"`
		Aliases   *[]string `json:"aliases"`
		Summary   string    `json:"summary"`
		Markdown  string    `json:"markdown"`
	}
	d := json.NewDecoder(strings.NewReader(strings.TrimSpace(answer)))
	d.DisallowUnknownFields()
	if d.Decode(&result) != nil || d.Decode(new(any)) != io.EOF || result.Supported == nil || result.Aliases == nil ||
		len(*result.Aliases) > 32 {
		return WikiAssetReconstructionOutput{}, invalid
	}
	result.Title, result.Summary = strings.TrimSpace(result.Title), strings.TrimSpace(result.Summary)
	result.Markdown = strings.TrimSpace(result.Markdown)
	if !*result.Supported {
		if result.Title != "" || result.Summary != "" || result.Markdown != "" || len(*result.Aliases) != 0 {
			return WikiAssetReconstructionOutput{}, invalid
		}
		return WikiAssetReconstructionOutput{parsed: true, kind: "page"}, nil
	}
	if result.Title == "" || len(result.Title) > 512 || result.Summary == "" || result.Markdown == "" {
		return WikiAssetReconstructionOutput{}, invalid
	}
	for _, field := range append([]string{result.Title, result.Summary, result.Markdown}, (*result.Aliases)...) {
		linked, err := WikiHasInternalLink(ctx, "", field)
		if err != nil {
			return WikiAssetReconstructionOutput{}, err
		}
		if linked {
			return WikiAssetReconstructionOutput{}, invalid
		}
	}
	aliases := types.StringArray{}
	seen := map[string]bool{}
	for _, alias := range *result.Aliases {
		alias = strings.TrimSpace(alias)
		if alias == "" || len(alias) > 512 || strings.ContainsAny(alias, "\r\n") {
			return WikiAssetReconstructionOutput{}, invalid
		}
		if !seen[alias] {
			aliases = append(aliases, alias)
			seen[alias] = true
		}
	}
	return WikiAssetReconstructionOutput{
		parsed: true, supported: true, kind: "page", title: result.Title,
		aliases: aliases, summary: result.Summary, content: result.Markdown,
	}, nil
}

// This separate structural protocol accepts only the fresh index producer's
// current summary response; retained index title/aliases are never arguments.
func ParseWikiAssetIndexReconstructionOutput(ctx context.Context, answer string) (WikiAssetReconstructionOutput, error) {
	if err := ctx.Err(); err != nil {
		return WikiAssetReconstructionOutput{}, err
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return WikiAssetReconstructionOutput{}, ErrWikiMCPUnverified
	}
	return WikiAssetReconstructionOutput{
		parsed: true, supported: true, kind: "index", title: "Index",
		aliases: types.StringArray{}, summary: answer, content: answer,
	}, nil
}

func (o WikiAssetReconstructionOutput) matches(page *types.WikiPage) bool {
	return page != nil && o.parsed && o.supported && (o.kind == "index") ==
		(page.PageType == types.WikiPageTypeIndex) && page.Title == o.title && page.Content == o.content &&
		page.Summary == o.summary && wikiDigest(page.Aliases) == wikiDigest(o.aliases)
}
