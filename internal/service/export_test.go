package service

import (
	"strings"
	"time"

	"github.com/yuluo688/credit-manager/internal/store"
)

// AuthForSettlement is the legacy publish-then-commit handoff, kept so unit tests can
// stage a settled capture without a database. It returns any already-captured auth for the reservation and
// keeps the pending entry open while either auth or usage is still missing so a
// later usage.handle can backfill the settled ledger row.
func (s *Service) AuthForSettlement(reservationID, ledgerID string) store.AuthIdentity {
	if s == nil {
		return store.AuthIdentity{}
	}
	reservationID = strings.TrimSpace(reservationID)
	ledgerID = strings.TrimSpace(ledgerID)
	if reservationID == "" {
		return store.AuthIdentity{}
	}

	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.ensureAuthPendingLocked()
	s.pruneAuthPendingLocked(time.Now())
	pending := s.authPending[reservationID]
	if pending == nil {
		return store.AuthIdentity{}
	}
	if pending.hasAuth {
		auth := pending.auth
		if pending.hasUsage {
			s.retireCaptureLocked(reservationID)
		} else if ledgerID != "" {
			pending.ledgerID = ledgerID
		}
		return auth
	}
	if ledgerID != "" {
		pending.ledgerID = ledgerID
	}
	return store.AuthIdentity{}
}

func (s *Service) upstreamResponseModelForSettlement(reservationID string) string {
	if s == nil {
		return ""
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.pruneAuthPendingLocked(time.Now())
	if pending := s.authPending[strings.TrimSpace(reservationID)]; pending != nil {
		return pending.upstreamResponseModel
	}
	return ""
}
