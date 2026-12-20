package repository

import (
	"reflect"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestNativeWikiA0RepositoryFactoriesCannotConstructAnOwner(t *testing.T) {
	root, mock := nativeNamespaceAffinityRoot(t)
	for _, frame := range []*gorm.DB{nil, root, root.Session(&gorm.Session{NewDB: true})} {
		user, err := NewNativeWikiNamespaceA0UserRead(&userRepository{db: root}, frame)
		require.Error(t, err)
		require.Nil(t, user)
		member, err := NewNativeWikiNamespaceA0MemberRead(&tenantMemberRepository{db: root}, frame)
		require.Error(t, err)
		require.Nil(t, member)
		tenant, err := NewNativeWikiNamespaceA0TenantRead(&tenantRepository{db: root}, frame)
		require.Error(t, err)
		require.Nil(t, tenant)
	}
	for _, wrapped := range []any{nil, (*userRepository)(nil), &nativeNamespacePromotedUser{&userRepository{db: root}}, &knowledgeBaseRepository{db: root}} {
		read, err := NewNativeWikiNamespaceA0UserRead(wrapped, root)
		require.Error(t, err)
		require.Nil(t, read)
	}
	require.NoError(t, mock.ExpectationsWereMet(), "no factory predicate may invoke the original driver")
}

func TestNativeWikiA0RepositoryFacadeInterfacesStayNarrow(t *testing.T) {
	for _, test := range []struct {
		typ     reflect.Type
		methods []string
	}{
		{reflect.TypeOf((*access.WebUserLookup)(nil)).Elem(), []string{"GetUserByID"}},
		{reflect.TypeOf((*NativeWikiNamespaceA0MemberRead)(nil)).Elem(), []string{"Get", "ListByUser"}},
		{reflect.TypeOf((*access.WebTenantLookup)(nil)).Elem(), []string{"GetTenantsByIDs"}},
	} {
		require.Equal(t, len(test.methods), test.typ.NumMethod())
		for _, method := range test.methods {
			_, ok := test.typ.MethodByName(method)
			require.True(t, ok)
		}
	}
	for _, typ := range []reflect.Type{reflect.TypeOf(&nativeA0UserRead{}), reflect.TypeOf(&nativeA0MemberRead{}), reflect.TypeOf(&nativeA0TenantRead{})} {
		for _, method := range []string{"Create", "Update", "Delete", "DB", "Query", "QueryRow", "Raw", "Rows", "Exec", "BeginTx", "Commit", "Rollback"} {
			_, ok := typ.MethodByName(method)
			require.False(t, ok, "unexpected facade terminal %s", method)
		}
	}
}
