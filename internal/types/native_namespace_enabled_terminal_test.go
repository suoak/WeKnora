package types

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type promotedEnabledTerminal struct{ NativeWikiNamespaceD1Terminal }

// This tests only the pure closed concrete dispatcher, not a transaction,
// source proof or owner issuance. Actual ownership remains independently
// enforced by the nominal pool and genuine service control.
func TestNativeEnabledTerminalConcreteDispatch(t *testing.T) {
	original, view := &gorm.DB{}, &gorm.DB{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	terminal := &nativeD1Terminal{db: view, ctx: ctx, kind: NativeWikiNamespaceD1Document, enabledOriginal: original, enabledPending: true}
	require.True(t, CheckNativeEnabledD1ConcreteTerminal(terminal, original, view, ctx, NativeWikiNamespaceD1Document, true))
	var typedNil *nativeD1Terminal
	for _, bad := range []NativeWikiNamespaceD1Terminal{nil, typedNil, &promotedEnabledTerminal{terminal}, (*promotedEnabledTerminal)(nil)} {
		require.False(t, CheckNativeEnabledD1ConcreteTerminal(bad, original, view, ctx, NativeWikiNamespaceD1Document, true))
	}
	require.False(t, CheckNativeEnabledD1ConcreteTerminal(terminal, &gorm.DB{}, view, ctx, NativeWikiNamespaceD1Document, true))
	require.False(t, CheckNativeEnabledD1ConcreteTerminal(terminal, original, &gorm.DB{}, ctx, NativeWikiNamespaceD1Document, true))
	require.False(t, CheckNativeEnabledD1ConcreteTerminal(terminal, original, view, context.Background(), NativeWikiNamespaceD1Document, true))
	require.False(t, CheckNativeEnabledD1ConcreteTerminal(terminal, original, view, ctx, NativeWikiNamespaceD1KnowledgeBase, true))
	require.False(t, CheckNativeEnabledD1ConcreteTerminal(terminal, original, view, ctx, NativeWikiNamespaceD1Document, false))
	terminal.enabledPending = false
	require.False(t, CheckNativeEnabledD1ConcreteTerminal(terminal, original, view, ctx, NativeWikiNamespaceD1Document, true), "issued terminal cannot be presented as a new constructor instance")
}
