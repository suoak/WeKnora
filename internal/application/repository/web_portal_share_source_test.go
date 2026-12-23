package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
)

func TestWebSharedSourceFactsIntersectTheSameLiveOrganizationAndAuthor(t *testing.T) {
	for _, change := range []string{
		"valid", "owner_administered", "owner_created", "author_disabled", "author_removed",
		"author_role", "org_deleted",
		"recipient_removed", "source_org_removed", "share_deleted", "foreign_owner", "unrelated_live_share",
	} {
		t.Run(change, func(t *testing.T) {
			f := newEnterpriseFixture(t)
			exec := func(sql string, args ...any) { require.NoError(t, f.db.Exec(sql, args...).Error) }
			for _, ddl := range []string{
				`ALTER TABLE knowledge_bases ADD COLUMN creator_id text DEFAULT 'owner'`,
				`ALTER TABLE tenant_members ADD COLUMN deleted_at datetime`,
				`CREATE TABLE organizations(id text PRIMARY KEY,deleted_at datetime)`,
				`CREATE TABLE organization_tenant_members(organization_id text,tenant_id bigint,role text)`,
				`CREATE TABLE kb_shares(id text,knowledge_base_id text,organization_id text,source_tenant_id bigint,
shared_by_user_id text,permission text,deleted_at datetime)`,
				`INSERT INTO organizations VALUES('org',NULL),('unrelated',NULL)`,
				`INSERT INTO organization_tenant_members
VALUES('org',99,'admin'),('org',1,'viewer'),('unrelated',99,'admin')`,
				`INSERT INTO tenant_members(tenant_id,user_id,status,role) VALUES(99,'A','active','admin')`,
				`INSERT INTO kb_shares VALUES('share','public-kb','org',99,'A','viewer',NULL)`,
			} {
				exec(ddl)
			}
			lookup := &webSharedPolicyLookup{f.repo}
			require.NoError(t, lookup.CheckWebShareSource(context.Background(), 99, "public-kb", 1))
			owner := uint64(99)
			switch change {
			case "owner_administered", "owner_created":
				exec("UPDATE tenant_members SET role='owner' WHERE user_id='A'")
				if change == "owner_created" {
					exec("UPDATE knowledge_bases SET creator_id='A'")
				}
			case "author_disabled":
				exec("UPDATE users SET is_active=false WHERE id='A'")
			case "author_removed":
				exec("UPDATE tenant_members SET status='disabled' WHERE user_id='A'")
			case "author_role":
				exec("UPDATE tenant_members SET role='viewer' WHERE user_id='A'")
			case "org_deleted":
				exec("UPDATE organizations SET deleted_at=CURRENT_TIMESTAMP WHERE id='org'")
			case "recipient_removed":
				exec("DELETE FROM organization_tenant_members WHERE tenant_id=1")
			case "source_org_removed":
				exec("DELETE FROM organization_tenant_members WHERE organization_id='org' AND tenant_id=99")
			case "share_deleted":
				exec("UPDATE kb_shares SET deleted_at=CURRENT_TIMESTAMP")
			case "foreign_owner":
				owner = 1
			case "unrelated_live_share":
				exec("UPDATE tenant_members SET status='disabled' WHERE user_id='A'")
				exec("UPDATE tenant_members SET role='admin' WHERE user_id='B'")
				exec("INSERT INTO kb_shares VALUES('other','public-kb','unrelated',99,'B','viewer',NULL)")
			}
			err := lookup.CheckWebShareSource(context.Background(), owner, "public-kb", 1)
			if change == "valid" || change == "owner_administered" || change == "owner_created" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, access.ErrForbidden)
			}
		})
	}
}
