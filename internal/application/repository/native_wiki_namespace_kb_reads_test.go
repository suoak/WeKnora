package repository

import (
	"context"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

type k1PromotedRepository struct{ *knowledgeBaseRepository }

func TestNativeWikiK1RepositoryRequiresOwnedConstructingFrame(t *testing.T) {
	root, mock := nativeNamespaceAffinityRoot(t)
	native := &knowledgeBaseRepository{db: root, contentClocks: true, contentDocuments: true, contentEntries: true}
	for _, original := range []any{native, nil, (*knowledgeBaseRepository)(nil), &k1PromotedRepository{native}, &userRepository{db: root}} {
		read, err := NewNativeWikiNamespaceKBRead(original, root)
		require.Error(t, err)
		require.Nil(t, read)
	}
	require.NoError(t, mock.ExpectationsWereMet(), "no factory/schema probe on an unowned frame")
}

func TestNativeWikiK1RepositoryMethodSetIsReadOnly(t *testing.T) {
	iface := reflect.TypeOf((*NativeWikiNamespaceKBRead)(nil)).Elem()
	require.Equal(t, 1, iface.NumMethod())
	require.Equal(t, "GetKnowledgeBaseByID", iface.Method(0).Name)
	typ := reflect.TypeOf(&nativeKBRead{})
	for _, name := range []string{"Create", "Update", "Delete", "DB", "Raw", "Rows", "Exec", "Commit", "Rollback", "BeginTx"} {
		_, present := typ.MethodByName(name)
		require.False(t, present)
	}
}

func TestNativeWikiK1CapturedFlagsDriftRefusesBeforeDriver(t *testing.T) {
	root, mock := nativeNamespaceAffinityRoot(t)
	for _, field := range []string{"clocks", "documents", "entries"} {
		t.Run(field, func(t *testing.T) {
			original := &knowledgeBaseRepository{db: root, contentClocks: true, contentDocuments: true, contentEntries: true}
			read := &nativeKBRead{original: original, clocks: true, documents: true, entries: true}
			switch field {
			case "clocks":
				original.contentClocks = false
			case "documents":
				original.contentDocuments = false
			case "entries":
				original.contentEntries = false
			}
			row, err := read.GetKnowledgeBaseByID(context.Background(), "kb")
			require.Error(t, err)
			require.Nil(t, row)
		})
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
