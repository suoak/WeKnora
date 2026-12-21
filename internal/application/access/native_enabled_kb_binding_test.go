package access

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func enabledKBOptionsFixture(t *testing.T) (*nativeA0Pool, *NativeWikiNamespaceA0Call, *nativeD1TerminalState) {
	t.Helper()
	s := &nativeA0State{phase: nativeA0Active}
	c := &NativeWikiNamespaceA0Call{state: s, role: NativeWikiNamespaceKBs, n: &nativeDefaultNamespaceCall{
		enabledKBFlags: nativeEnabledKBFlagsState{set: true, clocks: true, documents: true, entries: true},
	}}
	c.ctx = nil
	s.current = c
	header := types.NativeWikiNamespaceD1Header{Kind: types.NativeWikiNamespaceD1KnowledgeBase, Count: 1, MaxRowBytes: 4, TotalBytes: 8}
	clock := types.NativeEnabledD1KBClockRecord{Count: 1, MaxRowBytes: 8, TotalBytes: 8}
	addition := types.NativeEnabledD1KBClockRecord{Count: 1, MaxRowBytes: 8, TotalBytes: 8}
	c.n.enabledClockRecords[0] = nativeEnabledClockRecordState{set: true, record: clock, ordinal: 1, header: types.NativeWikiNamespaceD1Header{Kind: types.NativeWikiNamespaceD1KnowledgeBaseClock, Count: 1, MaxRowBytes: 8, TotalBytes: 8}}
	c.n.enabledClockRecords[1] = nativeEnabledClockRecordState{set: true, record: addition, ordinal: 2, header: types.NativeWikiNamespaceD1Header{Kind: types.NativeWikiNamespaceD1KnowledgeBaseAddition, Count: 1, MaxRowBytes: 8, TotalBytes: 8}}
	tstate := &nativeD1TerminalState{kind: types.NativeWikiNamespaceD1KnowledgeBase, header: header, clockKinds: 3}
	p := &nativeA0Pool{state: s}
	return p, c, tstate
}

func TestEnabledKBOptionsBinding(t *testing.T) {
	p, c, ts := enabledKBOptionsFixture(t)
	gate := types.NativeEnabledKBScanOptions{Clocks: true, Documents: true, Entries: true,
		Clock:    types.NativeEnabledD1KBClockRecord{Count: 1, MaxRowBytes: 8, TotalBytes: 8},
		Addition: types.NativeEnabledD1KBClockRecord{Count: 1, MaxRowBytes: 8, TotalBytes: 8}}
	require.NoError(t, p.enabledKBOptionsLocked(c, gate, ts))
	// Replay of the consumed records is refused before any material.
	require.ErrorIs(t, p.enabledKBOptionsLocked(c, gate, ts), types.ErrNativeWikiNamespaceD1)
	// Wrong Entries was refused before consumption and stays refused.
	p2, c2, ts2 := enabledKBOptionsFixture(t)
	bad := gate
	bad.Entries = false
	require.ErrorIs(t, p2.enabledKBOptionsLocked(c2, bad, ts2), types.ErrNativeWikiNamespaceD1)
	// Modified clock record is refused.
	p3, c3, ts3 := enabledKBOptionsFixture(t)
	badClock := gate
	badClock.Clock.TotalBytes = 16
	require.ErrorIs(t, p3.enabledKBOptionsLocked(c3, badClock, ts3), types.ErrNativeWikiNamespaceD1)
	// Modified addition record is refused.
	p4, c4, ts4 := enabledKBOptionsFixture(t)
	badAdd := gate
	badAdd.Addition.MaxRowBytes = 4
	require.ErrorIs(t, p4.enabledKBOptionsLocked(c4, badAdd, ts4), types.ErrNativeWikiNamespaceD1)
	// Clock kind bits must match the requested options.
	p5, c5, ts5 := enabledKBOptionsFixture(t)
	ts5.clockKinds = 1
	require.ErrorIs(t, p5.enabledKBOptionsLocked(c5, gate, ts5), types.ErrNativeWikiNamespaceD1)
}

func TestEnabledKBOptionsEmptyKBNoClockRecords(t *testing.T) {
	p, c, ts := enabledKBOptionsFixture(t)
	// Empty outer KB: facade flags remain true, no clock records or bits.
	c.n.enabledClockRecords[0] = nativeEnabledClockRecordState{}
	c.n.enabledClockRecords[1] = nativeEnabledClockRecordState{}
	ts.header.Count = 0
	ts.header.MaxRowBytes = 0
	ts.header.TotalBytes = 0
	ts.clockKinds = 0
	opts := types.NativeEnabledKBScanOptions{Clocks: true, Documents: true, Entries: true}
	require.NoError(t, p.enabledKBOptionsLocked(c, opts, ts))
	// Stray clock record on empty KB is refused.
	p2, c2, ts2 := enabledKBOptionsFixture(t)
	ts2.header.Count = 0
	ts2.clockKinds = 0
	require.ErrorIs(t, p2.enabledKBOptionsLocked(c2, opts, ts2), types.ErrNativeWikiNamespaceD1)
}
