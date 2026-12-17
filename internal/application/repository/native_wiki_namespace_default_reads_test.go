package repository

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Shape/method-set units only; actual native DB reads are in access N1 fixtures.
type n1PromotedDocumentRepository struct{ *knowledgeRepository }

func TestNativeWikiN1RepositoryShapeRejectsGraftedOrPromotedHandles(t *testing.T) {
	frame := &gorm.DB{}
	foreign := &gorm.DB{}
	require.Error(t, nativeNReadShape(&nativeNDocumentRead{original: &knowledgeRepository{db: frame}, native: &knowledgeRepository{db: foreign}, frame: frame}))
	require.Error(t, nativeNReadShape(&nativeNKBRead{original: &knowledgeBaseRepository{db: frame, contentClocks: true}, native: &knowledgeBaseRepository{db: frame}, frame: frame}))
	require.Error(t, CheckNativeWikiNamespaceNDocumentRoot(&n1PromotedDocumentRepository{&knowledgeRepository{db: frame}}, frame))
	require.Error(t, nativeNReadShape((*nativeNDocumentRead)(nil)))
}

func TestNativeWikiN1DocumentReadInterfaceIsTwoReadsOnly(t *testing.T) {
	var _ NativeWikiNamespaceNDocumentRows = (*nativeNDocumentRead)(nil)
	// Reflect only the concrete Go method set, not callback semantics or authority.
	typ := reflect.TypeOf(&nativeNDocumentRead{})
	require.Equal(t, 2, typ.NumMethod())
	require.Equal(t, "GetKnowledgeByID", typ.Method(0).Name)
	require.Equal(t, "GetKnowledgeByIDOnly", typ.Method(1).Name)
}
