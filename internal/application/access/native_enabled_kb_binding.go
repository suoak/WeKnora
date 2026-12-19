package access

import (
	"github.com/Tencent/WeKnora/internal/types"
)

// BindNativeEnabledKBFlags records the immutable content-clock facade flags of
// the single fixed enabled KB reader on its current call. It is not authority;
// the owner verifies each measured clock/addition record against the same
// call before any material scan.
func BindNativeEnabledKBFlags(call *NativeWikiNamespaceA0Call, clocks, documents, entries bool) error {
	if call == nil || call.state == nil || call.n == nil || call.role != NativeWikiNamespaceKBs {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	s := call.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != call || s.phase != nativeA0Active || s.poison != nil || call.n.enabledKBFlags.set {
		s.poison = s.poisonJoin(60, ErrNativeWikiNamespaceUnsupportedProfile)
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	call.n.enabledKBFlags = nativeEnabledKBFlagsState{set: true, clocks: clocks, documents: documents, entries: entries}
	return nil
}

// enabledKBOptionsLocked verifies every scan option against the exact
// recorded KB facade flags and same-call measured clock/addition records.
func (p *nativeA0Pool) enabledKBOptionsLocked(c *NativeWikiNamespaceA0Call, opts types.NativeEnabledKBScanOptions, t *nativeD1TerminalState) error {
	if c == nil || c.n == nil || t == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	flags := c.n.enabledKBFlags
	if !flags.set || flags.clocks != opts.Clocks || flags.documents != opts.Documents || flags.entries != opts.Entries {
		return types.ErrNativeWikiNamespaceD1
	}
	if t.header.Count == 0 {
		// The original empty-KB branch never measures the two clock recipes;
		// immutable facade flags still travel with the scan, but no clock
		// record or kind may be present.
		if t.clockKinds != 0 || c.n.enabledClockRecords[0].set || c.n.enabledClockRecords[1].set ||
			opts.Clock != (types.NativeEnabledD1KBClockRecord{}) || opts.Addition != (types.NativeEnabledD1KBClockRecord{}) {
			return types.ErrNativeWikiNamespaceD1
		}
		return nil
	}
	if c.n.enabledClockRecords[0].consumed || c.n.enabledClockRecords[1].consumed {
		return types.ErrNativeWikiNamespaceD1
	}
	wantBits := uint8(0)
	if opts.Clocks {
		wantBits |= 1
	}
	if opts.Documents {
		wantBits |= 2
	}
	if t.clockKinds != wantBits {
		return types.ErrNativeWikiNamespaceD1
	}
	want := func(slot int, requested bool, kind types.NativeWikiNamespaceD1Kind, rec types.NativeEnabledD1KBClockRecord) error {
		stored := c.n.enabledClockRecords[slot]
		if !requested {
			if stored.set || stored.record != (types.NativeEnabledD1KBClockRecord{}) {
				return types.ErrNativeWikiNamespaceD1
			}
			return nil
		}
		if !stored.set || stored.consumed || stored.header.Kind != kind || stored.record != rec || stored.ordinal == 0 ||
			stored.header.Count != rec.Count || stored.header.MaxRowBytes != rec.MaxRowBytes || stored.header.TotalBytes != rec.TotalBytes ||
			(rec.Count == 0) != stored.fenced {
			return types.ErrNativeWikiNamespaceD1
		}
		return nil
	}
	if err := want(0, opts.Clocks, types.NativeWikiNamespaceD1KnowledgeBaseClock, opts.Clock); err != nil {
		return err
	}
	if err := want(1, opts.Documents, types.NativeWikiNamespaceD1KnowledgeBaseAddition, opts.Addition); err != nil {
		return err
	}
	if opts.Clocks {
		c.n.enabledClockRecords[0].consumed = true
	}
	if opts.Documents {
		c.n.enabledClockRecords[1].consumed = true
	}
	return nil
}
