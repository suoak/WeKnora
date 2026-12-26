package types

import "testing"

func TestPortalManifestMetadataQueryBounds(t *testing.T) {
	for _, q := range []PortalManifestMetadataQuery{
		{Kind: PortalManifestMetadataList, Limit: 20},
		{Kind: PortalManifestMetadataList, Keyword: "%_!", Offset: 999900, Limit: 100},
		{Kind: PortalManifestMetadataSearch, Keyword: "literal", Limit: 101},
	} {
		if !q.Valid() {
			t.Fatalf("valid bounded query rejected: %+v", q)
		}
	}
	for _, q := range []PortalManifestMetadataQuery{
		{},
		{Kind: PortalManifestMetadataList, Limit: 101},
		{Kind: PortalManifestMetadataList, Offset: -1, Limit: 20},
		{Kind: PortalManifestMetadataList, Offset: 999901, Limit: 20},
		{Kind: PortalManifestMetadataSearch, Keyword: "", Limit: 10},
		{Kind: PortalManifestMetadataSearch, Keyword: " literal ", Limit: 10},
		{Kind: PortalManifestMetadataSearch, Keyword: "literal", Offset: 1, Limit: 10},
		{Kind: PortalManifestMetadataSearch, Keyword: "literal", Limit: 102},
	} {
		if q.Valid() {
			t.Fatalf("invalid scope/query accepted: %+v", q)
		}
	}
}
