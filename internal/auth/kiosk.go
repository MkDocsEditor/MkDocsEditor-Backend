package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Kiosk accounts belong to a shared screen (a SmartScreen at the door). Their session can act
// as a family member who draws a pattern on a 3x3 grid. The acting user is an overlay on the
// session in memory: every request of the session then runs as that user, the cookie stays
// the same and nothing secret is stored on the device. See docs/auth.md section 18.

const (
	// KioskIdleTimeout is how long an acting user stays without a touch
	KioskIdleTimeout = 2 * time.Minute

	// PatternMinDots and PatternDots are the shortest allowed pattern and the number of dots of the grid
	PatternMinDots = 4
	PatternDots    = 9

	kioskFreeTries   = 5
	kioskLockBase    = 10 * time.Minute
	kioskLockMax     = time.Hour
	kioskSweepPeriod = 5 * time.Second
)

// ErrNotKiosk is returned when a session of a normal account uses a kiosk endpoint
var ErrNotKiosk = errors.New("this is no kiosk account")

// ErrInvalidPattern is returned for a pattern that is too short, has repeated dots or dots outside the grid
var ErrInvalidPattern = fmt.Errorf("a pattern has %d to %d different dots, numbered 0 to %d", PatternMinDots, PatternDots, PatternDots-1)

// ErrKioskRole is returned when an account that is no reader is made a kiosk account
var ErrKioskRole = errors.New("only readers can be kiosk accounts")

// ErrKioskPattern is returned when a kiosk account gets a pattern
var ErrKioskPattern = errors.New("kiosk accounts cannot have a pattern")

// WrongPatternError is returned for a wrong pattern
type WrongPatternError struct {
	TriesLeft int
	Until     time.Time
}

func (e *WrongPatternError) Error() string {
	return "wrong pattern"
}

// PatternLockedError is returned while the pattern of an account is locked after wrong tries
type PatternLockedError struct {
	Until time.Time
}

func (e *PatternLockedError) Error() string {
	return "the pattern is locked after wrong tries"
}

// KioskUser is an account that can be switched to
type KioskUser struct {
	ID          string     `json:"id"`
	DisplayName string     `json:"displayName"`
	Color       string     `json:"color"`
	Avatar      *string    `json:"avatar"`
	LockedUntil *time.Time `json:"lockedUntil"`
}

type kioskActing struct {
	accountID string
	until     time.Time
}

// patternKey turns the dots of a pattern into the string that is hashed
func patternKey(dots []int) (string, error) {
	if len(dots) < PatternMinDots || len(dots) > PatternDots {
		return "", ErrInvalidPattern
	}
	seen := [PatternDots]bool{}
	parts := make([]string, len(dots))
	for i, d := range dots {
		if d < 0 || d >= PatternDots || seen[d] {
			return "", ErrInvalidPattern
		}
		seen[d] = true
		parts[i] = strconv.Itoa(d)
	}
	return "kiosk-pattern:" + strings.Join(parts, "-"), nil
}

// setKioskFlag makes an account a kiosk account or a normal one. A kiosk account has no
// pattern; the caller checks the role.
func (s *Service) setKioskFlag(tx execer, id string, kiosk bool, now time.Time) error {
	if _, err := tx.Exec("UPDATE accounts SET kiosk = ?, updated_at = ? WHERE id = ?", kiosk, toMillis(now), id); err != nil {
		return err
	}
	if kiosk {
		_, err := tx.Exec("DELETE FROM kiosk_patterns WHERE account_id = ?", id)
		return err
	}
	return nil
}

// SetKioskPattern sets the pattern of an account that logged in recently (the caller checks)
func (s *Service) SetKioskPattern(accountID string, dots []int, ri RequestInfo) error {
	key, err := patternKey(dots)
	if err != nil {
		return err
	}
	u := s.UserByID(accountID)
	if u == nil || u.Status != StatusActive {
		return ErrNotFound
	}
	if u.Kiosk {
		return ErrKioskPattern
	}
	hash, err := HashPassword(key)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	s.kioskPatternMu.Lock()
	defer s.kioskPatternMu.Unlock()
	if _, err = s.db.Exec(`INSERT INTO kiosk_patterns (account_id, hash, created_at) VALUES (?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET hash = excluded.hash, created_at = excluded.created_at, failures = 0, locked_until = 0`,
		accountID, hash, toMillis(now)); err != nil {
		return err
	}
	s.Audit(AuditEvent{Type: AuditKioskPatternSet, ActorID: accountID, TargetID: accountID, IP: ri.IP, UserAgent: ri.UserAgent})
	return nil
}

// RemoveKioskPattern deletes the pattern of an account
func (s *Service) RemoveKioskPattern(accountID string, ri RequestInfo) error {
	s.kioskPatternMu.Lock()
	defer s.kioskPatternMu.Unlock()
	res, err := s.db.Exec("DELETE FROM kiosk_patterns WHERE account_id = ?", accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.Audit(AuditEvent{Type: AuditKioskPatternRemoved, ActorID: accountID, TargetID: accountID, IP: ri.IP, UserAgent: ri.UserAgent})
	s.endKioskUsers(accountID)
	return nil
}

// HasKioskPattern reports whether the account has a pattern
func (s *Service) HasKioskPattern(accountID string) bool {
	var n int
	err := s.db.QueryRow("SELECT COUNT(*) FROM kiosk_patterns WHERE account_id = ?", accountID).Scan(&n)
	return err == nil && n > 0
}

// KioskUsers lists the active accounts with a pattern: the accounts a kiosk session can switch to
func (s *Service) KioskUsers() ([]*KioskUser, error) {
	rows, err := s.db.Query("SELECT account_id, locked_until FROM kiosk_patterns")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	now := s.now()
	out := []*KioskUser{}
	for rows.Next() {
		var id string
		var locked int64
		if err = rows.Scan(&id, &locked); err != nil {
			return nil, err
		}
		u := s.UserByID(id)
		if u == nil || u.Status != StatusActive || u.Kiosk {
			continue
		}
		k := &KioskUser{ID: u.ID, DisplayName: u.DisplayName, Color: u.Color, Avatar: u.Avatar}
		if until := fromMillis(locked); until.After(now) {
			k.LockedUntil = &until
		}
		out = append(out, k)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	sortKioskUsers(out)
	return out, nil
}

func sortKioskUsers(users []*KioskUser) {
	for i := 1; i < len(users); i++ {
		for j := i; j > 0 && strings.ToLower(users[j].DisplayName) < strings.ToLower(users[j-1].DisplayName); j-- {
			users[j], users[j-1] = users[j-1], users[j]
		}
	}
}

// KioskSwitch lets a session of a kiosk account act as the account that owns the pattern.
// Wrong patterns count; after kioskFreeTries in a row the pattern is locked for a time that
// doubles with every further wrong try.
func (s *Service) KioskSwitch(sess *Session, userID string, dots []int, ri RequestInfo) (*User, time.Time, error) {
	if err := s.requireKioskSession(sess); err != nil {
		return nil, time.Time{}, err
	}
	key, err := patternKey(dots)
	if err != nil {
		return nil, time.Time{}, err
	}
	target := s.UserByID(userID)
	if target == nil || target.Status != StatusActive || target.Kiosk {
		return nil, time.Time{}, ErrNotFound
	}

	s.kioskPatternMu.Lock()
	defer s.kioskPatternMu.Unlock()
	var hash string
	var failures int
	var locked int64
	err = s.db.QueryRow("SELECT hash, failures, locked_until FROM kiosk_patterns WHERE account_id = ?", userID).Scan(&hash, &failures, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, ErrNotFound
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	now := s.now().UTC()
	if until := fromMillis(locked); until.After(now) {
		return nil, time.Time{}, &PatternLockedError{Until: until}
	}
	if ok, _ := VerifyPassword(hash, key); !ok {
		return nil, time.Time{}, s.kioskFailed(sess, userID, failures+1, now, ri)
	}
	if s.SecondFactorSetupRequired(target) {
		return nil, time.Time{}, ErrSecondFactorRequired
	}
	if _, err = s.db.Exec("UPDATE kiosk_patterns SET failures = 0, locked_until = 0 WHERE account_id = ?", userID); err != nil {
		return nil, time.Time{}, err
	}
	until := now.Add(s.kioskIdle)
	s.kioskMu.Lock()
	previous := s.kioskActing[sess.ID]
	s.kioskActing[sess.ID] = &kioskActing{accountID: userID, until: until}
	s.kioskMu.Unlock()
	if previous != nil {
		// the connections of the user before are closed, the client reconnects
		s.notifyRevoked(RevokeEvent{SessionID: sess.ID, Reason: RevokeKiosk})
	}
	s.Audit(AuditEvent{Type: AuditKioskSwitched, ActorID: userID, TargetID: sess.AccountID, IP: ri.IP, UserAgent: ri.UserAgent})
	return kioskView(target), until, nil
}

// kioskFailed counts a wrong pattern and returns the error for it
func (s *Service) kioskFailed(sess *Session, userID string, failures int, now time.Time, ri RequestInfo) error {
	var lockedUntil time.Time
	if failures >= kioskFreeTries {
		lock := kioskLockBase
		for i := kioskFreeTries; i < failures && lock < kioskLockMax; i++ {
			lock *= 2
		}
		lockedUntil = now.Add(min(lock, kioskLockMax))
	}
	if _, err := s.db.Exec("UPDATE kiosk_patterns SET failures = ?, locked_until = ? WHERE account_id = ?", failures, toMillis(lockedUntil), userID); err != nil {
		return err
	}
	details := map[string]any{"failures": failures, "kioskSession": sess.ID}
	typ := AuditKioskFailed
	if !lockedUntil.IsZero() {
		typ = AuditKioskLocked
		details["lockedUntil"] = lockedUntil
	}
	s.Audit(AuditEvent{Type: typ, ActorID: sess.AccountID, TargetID: userID, IP: ri.IP, UserAgent: ri.UserAgent, Details: details})
	if !lockedUntil.IsZero() {
		return &PatternLockedError{Until: lockedUntil}
	}
	return &WrongPatternError{TriesLeft: kioskFreeTries - failures}
}

// requireKioskSession checks that the session belongs to an active kiosk account
func (s *Service) requireKioskSession(sess *Session) error {
	if sess == nil {
		return ErrNotKiosk
	}
	u := s.UserByID(sess.AccountID)
	if u == nil || u.Status != StatusActive || !u.Kiosk {
		return ErrNotKiosk
	}
	return nil
}

// IsKioskSession reports whether the session belongs to a kiosk account
func (s *Service) IsKioskSession(sess *Session) bool {
	return s.requireKioskSession(sess) == nil
}

// KioskTouch moves the end of the acting user of a session by the idle time. It reports
// false when the session acts as nobody.
func (s *Service) KioskTouch(sess *Session) (time.Time, bool) {
	now := s.now().UTC()
	s.kioskMu.Lock()
	defer s.kioskMu.Unlock()
	a := s.kioskActing[sess.ID]
	if a == nil || !now.Before(a.until) {
		return time.Time{}, false
	}
	a.until = now.Add(s.kioskIdle)
	return a.until, true
}

// KioskReturn ends the acting user of a session
func (s *Service) KioskReturn(sess *Session, ri RequestInfo) error {
	if err := s.requireKioskSession(sess); err != nil {
		return err
	}
	s.kioskMu.Lock()
	a := s.kioskActing[sess.ID]
	delete(s.kioskActing, sess.ID)
	s.kioskMu.Unlock()
	if a != nil {
		s.notifyRevoked(RevokeEvent{SessionID: sess.ID, Reason: RevokeKiosk})
		s.Audit(AuditEvent{Type: AuditKioskReturned, ActorID: a.accountID, TargetID: sess.AccountID, IP: ri.IP, UserAgent: ri.UserAgent})
	}
	return nil
}

// KioskActing returns the user a session acts as and until when, or nil. The user is the
// account as it is now (a disabled account ends the overlay), with the role of an admin
// capped to editor: nobody administers the wiki from a screen at the door.
func (s *Service) KioskActing(sess *Session) (*User, time.Time) {
	if !s.IsKioskSession(sess) {
		return nil, time.Time{}
	}
	s.kioskMu.Lock()
	a := s.kioskActing[sess.ID]
	s.kioskMu.Unlock()
	if a == nil || !s.now().Before(a.until) {
		return nil, time.Time{}
	}
	u := s.UserByID(a.accountID)
	if u == nil || u.Status != StatusActive || u.Kiosk {
		return nil, time.Time{}
	}
	return kioskView(u), a.until
}

// kioskActingAccount returns the id of the account a session acts as, or ""
func (s *Service) kioskActingAccount(sessionID string) string {
	s.kioskMu.Lock()
	defer s.kioskMu.Unlock()
	if a := s.kioskActing[sessionID]; a != nil && s.now().Before(a.until) {
		return a.accountID
	}
	return ""
}

func kioskView(u *User) *User {
	v := *u
	if v.Role == RoleAdmin {
		v.Role = RoleEditor
	}
	return &v
}

// endKioskUsers ends every overlay that acts as the account (its pattern is gone)
func (s *Service) endKioskUsers(accountID string) {
	s.kioskMu.Lock()
	var ended []string
	for sessionID, a := range s.kioskActing {
		if a.accountID == accountID {
			ended = append(ended, sessionID)
			delete(s.kioskActing, sessionID)
		}
	}
	s.kioskMu.Unlock()
	for _, id := range ended {
		s.notifyRevoked(RevokeEvent{SessionID: id, Reason: RevokeKiosk})
	}
}

// kioskSweeper ends the overlays that were not touched for the idle time
func (s *Service) kioskSweeper() {
	ticker := time.NewTicker(kioskSweepPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.sweepKiosk()
		}
	}
}

func (s *Service) sweepKiosk() {
	now := s.now()
	s.kioskMu.Lock()
	var ended []string
	for sessionID, a := range s.kioskActing {
		if !now.Before(a.until) {
			ended = append(ended, sessionID)
			delete(s.kioskActing, sessionID)
		}
	}
	s.kioskMu.Unlock()
	for _, id := range ended {
		s.notifyRevoked(RevokeEvent{SessionID: id, Reason: RevokeKiosk})
	}
}
