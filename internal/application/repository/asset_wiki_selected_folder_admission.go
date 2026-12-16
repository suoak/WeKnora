package repository

import (
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type wikiSelectedFolderRow struct {
	Folder   types.WikiFolder
	Physical string
}

type wikiSelectedFolderAdmission struct {
	page         *types.WikiPage
	pagePhysical string
	pageGo       string
	ids          map[string]bool
	fresh        *wikiGenerationProof
	chain        []wikiSelectedFolderRow // leaf to root; complete physical tuples
}

// Only the explicit selected capture may reconsider an ordinary denied folder
// read. Returned rows never leave private navigation digest construction.
// Nil capture retains guarded reads throughout publication/ordinary refresh.
func assetWikiRepairFolders(tx *gorm.DB, page *types.WikiPage, sources, texts []string,
	capture *wikiSelectedCapture,
) ([]wikiSelectedFolderRow, error) {
	ids := sourceIDSet(sources)
	var fresh *wikiGenerationProof
	preprove := func() error {
		if fresh != nil {
			return nil
		}
		if capture == nil || capture.proof.Tenant != page.TenantID || capture.proof.KB != page.KnowledgeBaseID ||
			capture.db.Statement.Context != tx.Statement.Context ||
			!wikiSamePool(capture.db.Statement.ConnPool, tx.Statement.ConnPool) {
			return ErrWikiMCPInputsChanged
		}
		if err := capture.enter(); err != nil {
			return err
		}
		var err error
		fresh, err = capture.currentSources(page, ids)
		return err
	}
	chain := []wikiSelectedFolderRow{}
	seen := map[string]bool{}
	for id := page.FolderID; id != ""; {
		if err := tx.Statement.Context.Err(); err != nil {
			return nil, err
		}
		if seen[id] || len(chain) >= 63 {
			return nil, errAssetWikiNavigationUnsupported
		}
		seen[id] = true
		var folder types.WikiFolder
		err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where(
			"id=? AND tenant_id=? AND knowledge_base_id=?", id, page.TenantID, page.KnowledgeBaseID).Take(&folder).Error
		if WikiLinkReadDenied(err) && capture != nil {
			if err := preprove(); err != nil {
				return nil, err
			}
			var rows []types.WikiFolder
			sql := "SELECT * FROM wiki_folders WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL LIMIT 2"
			if tx.Name() == "postgres" {
				sql += " FOR SHARE"
			}
			err = tx.Raw(sql, id, page.TenantID, page.KnowledgeBaseID).Scan(&rows).Error
			if err == nil {
				if len(rows) != 1 {
					return nil, errAssetWikiNavigationUnsupported
				}
				folder = rows[0]
			}
		}
		if WikiLinkReadDenied(err) {
			return nil, errAssetWikiNavigationUnsupported
		}
		if err != nil {
			return nil, err
		}
		if folder.ID != id || folder.TenantID != page.TenantID || folder.KnowledgeBaseID != page.KnowledgeBaseID ||
			folder.DeletedAt.Valid {
			return nil, errAssetWikiNavigationUnsupported
		}
		physical, err := types.WikiAssetMetadataPhysicalDigest(tx, "folder", id, page.TenantID, page.KnowledgeBaseID)
		if err != nil {
			return nil, err
		}
		chain = append(chain, wikiSelectedFolderRow{Folder: folder, Physical: physical})
		id = folder.ParentID
	}
	if len(chain) == 0 {
		return nil, errAssetWikiNavigationUnsupported
	}
	path := []string{}
	for i := len(chain) - 1; i >= 0; i-- {
		folder := chain[i].Folder
		if strings.TrimSpace(folder.Name) == "" || strings.Contains(folder.Name, "/") ||
			!assetWikiHasPhrase(texts, folder.Name) {
			return nil, errAssetWikiNavigationUnsupported
		}
		path = append(path, folder.Name)
		if folder.Path != strings.Join(path, "/") || folder.Depth != len(path) {
			return nil, errAssetWikiNavigationUnsupported
		}
	}
	if wikiDigest(path) != wikiDigest([]string(page.CategoryPath)) {
		return nil, errAssetWikiNavigationUnsupported
	}
	return chain, nil
}

// Register only after the complete navigation (including any parent) is
// supported. An unsupported page must not pin unused dependencies for siblings.
func (c *wikiSelectedCapture) pinFolders(page *types.WikiPage, sources []string, chain []wikiSelectedFolderRow) error {
	if err := c.enter(); err != nil {
		return err
	}
	ids := sourceIDSet(sources)
	fresh, err := c.currentSources(page, ids)
	if err != nil {
		return err
	}
	physical, err := types.WikiAssetMetadataPhysicalDigest(c.db, "page", page.ID, page.TenantID, page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	goDigest, err := types.WikiAssetMetadataGoDigest(page)
	if err != nil {
		return err
	}
	admission := &wikiSelectedFolderAdmission{page: page, pagePhysical: physical, pageGo: goDigest, ids: ids, fresh: fresh, chain: chain}
	if err := c.recheckFolders(admission); err != nil {
		return err
	}
	key := wikiDigest([]any{page.ID, wikiSelectionIDs(ids)})
	if previous := c.folders[key]; previous != nil && wikiDigest(previous.chain) != wikiDigest(chain) {
		return ErrWikiMCPInputsChanged
	}
	c.folders[key] = admission
	return nil
}

func (c *wikiSelectedCapture) recheckFolders(a *wikiSelectedFolderAdmission) error {
	// No private folder context is installed. Every recheck uses original
	// caller/task/private/source authority, with no earlier locks after KB.
	goDigest, err := types.WikiAssetMetadataGoDigest(a.page)
	if err != nil {
		return err
	}
	if goDigest != a.pageGo {
		return ErrWikiMCPInputsChanged
	}
	fresh, err := c.currentSources(a.page, a.ids)
	if err != nil {
		return err
	}
	if !wikiSelectedSubsetEqual(a.fresh, fresh, a.ids) {
		return ErrWikiMCPInputsChanged
	}
	if err := types.CheckAssetObservedVersions(c.db); err != nil {
		return err
	}
	physical, err := types.WikiAssetMetadataPhysicalDigest(c.db, "page", a.page.ID, a.page.TenantID, a.page.KnowledgeBaseID)
	if err != nil {
		return err
	}
	if physical != a.pagePhysical {
		return ErrWikiMCPInputsChanged
	}
	for _, row := range a.chain {
		physical, err := types.WikiAssetMetadataPhysicalDigest(c.db, "folder", row.Folder.ID, a.page.TenantID, a.page.KnowledgeBaseID)
		if err != nil {
			return err
		}
		if physical != row.Physical {
			return ErrWikiMCPInputsChanged
		}
	}
	return nil
}
