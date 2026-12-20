package access

// Accounting only: none of these records conveys namespace/source authority,
// a transaction, an adapted dependency, or permission to publish observations.
// All fields below are protected by the exact scope's observedMu.
type webScopeUse struct {
	nativeFrame      bool
	ownerReservation *webScopeReservation
	parentCompletion *nativeDefaultNamespaceCompletion
	scope            *WebKnowledgeReadScope
	issued           *webScopeUse
	active           bool
}

type webScopeAccountingStamp struct {
	version, epoch uint64
	incomplete     bool
}

type webScopeReservation struct {
	ownerUse         *webScopeUse
	parentCompletion *nativeDefaultNamespaceCompletion
	scope            *WebKnowledgeReadScope
	stamp            webScopeAccountingStamp
	active           bool
}

func (s *WebKnowledgeReadScope) coverageFailureLocked() {
	s.coverageIncomplete = true
	s.coverageEpoch++
}

func (s *WebKnowledgeReadScope) beginWebScopeUse() (*webScopeUse, error) {
	if s == nil {
		return nil, ErrForbidden
	}
	s.observedMu.Lock()

	if s.nativeReservation != nil || s.nativeUses == ^uint64(0) {
		s.coverageFailureLocked()
		s.observedMu.Unlock()
		return nil, ErrForbidden
	}
	s.nativeUses++
	use := &webScopeUse{scope: s, active: true}
	use.issued = use
	s.observedMu.Unlock()
	if s.nativeDefault != nil {
		if err := s.nativeDefault.beginActiveScopeUse(use); err != nil {
			use.finish()
			return nil, err
		}
		s.observedMu.Lock()
		use.nativeFrame = true
		s.observedMu.Unlock()
	}
	return use, nil
}

func (u *webScopeUse) valid(s *WebKnowledgeReadScope) error {
	if u == nil || u.issued != u || s == nil || u.scope != s {
		return ErrForbidden
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if u.ownerReservation != nil {
		r := u.ownerReservation
		if !u.active || r.ownerUse != u || r.scope != s || !r.active || s.nativeReservation != r || s.nativeUses != 0 || r.stamp != s.accountingStampLocked() || r.parentCompletion != u.parentCompletion || u.parentCompletion == nil {
			return ErrForbidden
		}
		return nil
	}
	if !u.active || s.nativeUses == 0 || s.nativeReservation != nil {
		return ErrForbidden
	}
	return nil
}

func (u *webScopeUse) finish() {
	if u == nil || u.issued != u || u.scope == nil {
		return
	}
	s := u.scope
	releaseFrame := false
	s.observedMu.Lock()
	if u.active {
		u.active = false
		releaseFrame = u.nativeFrame
		u.nativeFrame = false
		if u.ownerReservation != nil {
			if u.ownerReservation.ownerUse == u {
				u.ownerReservation.ownerUse = nil
			}
		} else {
			s.nativeUses--
		}
	}
	s.observedMu.Unlock()
	if releaseFrame && s.nativeDefault != nil {
		s.nativeDefault.endActiveScopeUse(u)
	}
}

func (s *WebKnowledgeReadScope) accountingStampLocked() webScopeAccountingStamp {
	return webScopeAccountingStamp{s.observationVersion, s.coverageEpoch, s.coverageIncomplete}
}

// No production caller. Try-exclusive admission is synchronized with ALL uses,
// including graph calls waiting to send to graphSlots. There is no slot probe,
// wait, scope clone, observation merge or callback-based completion authority.
func (s *WebKnowledgeReadScope) tryReserveNativeScope() (*webScopeReservation, error) {
	if s == nil {
		return nil, ErrForbidden
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if s.nativeUses != 0 || s.nativeReservation != nil || s.coverageIncomplete {
		return nil, ErrForbidden
	}
	r := &webScopeReservation{scope: s, stamp: s.accountingStampLocked(), active: true}
	s.nativeReservation = r
	return r, nil
}

func (r *webScopeReservation) check(s *WebKnowledgeReadScope) error {
	if r == nil || s == nil || r.scope != s {
		return ErrForbidden
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if !r.active || s.nativeReservation != r {
		return ErrForbidden
	}
	if s.nativeUses != 0 || r.ownerUse != nil || r.stamp != s.accountingStampLocked() {
		s.coverageFailureLocked()
		return ErrForbidden
	}
	return nil
}

func (r *webScopeReservation) release(s *WebKnowledgeReadScope) error {
	if r == nil || s == nil || r.scope != s {
		return ErrForbidden
	}
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if !r.active || s.nativeReservation != r || r.ownerUse != nil {
		return ErrForbidden
	}
	stable := s.nativeUses == 0 && r.ownerUse == nil && r.stamp == s.accountingStampLocked()
	r.active = false
	s.nativeReservation = nil
	if !stable {
		s.coverageFailureLocked()
		return ErrForbidden
	}
	return nil
}
