package users

import (
	"database/sql"
	"errors"
)

// External sign-in (OpenID Connect): which account an issuer's subject
// belongs to. Kept outside the numbered migrations so a fork-only feature
// never takes a schema version upstream may use; the table is created on
// first use and removed with its account (ON DELETE CASCADE).

// EnsureExternalLogins creates the mapping table when it is missing.
func (s *Store) EnsureExternalLogins() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS external_logins (
		issuer  TEXT NOT NULL,
		subject TEXT NOT NULL,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_at INTEGER NOT NULL,
		PRIMARY KEY (issuer, subject)
	)`)
	if err == nil {
		_, err = s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS external_logins_user ON external_logins(issuer, user_id)`)
	}
	return err
}

// UserByExternal returns the account linked to issuer+subject, ErrNotFound if none.
func (s *Store) UserByExternal(issuer, subject string) (*User, error) {
	var id int64
	err := s.db.QueryRow(`SELECT user_id FROM external_logins WHERE issuer = ? AND subject = ?`, issuer, subject).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetByID(id)
}

// HasExternal reports whether the account is already linked to a subject at issuer.
func (s *Store) HasExternal(issuer string, userID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM external_logins WHERE issuer = ? AND user_id = ?`, issuer, userID).Scan(&n)
	return n > 0, err
}

// LinkExternal links issuer+subject to the account. A subject or account
// already linked at this issuer is refused by the keys.
func (s *Store) LinkExternal(issuer, subject string, userID int64) error {
	_, err := s.db.Exec(`INSERT INTO external_logins (issuer, subject, user_id, created_at) VALUES (?, ?, ?, ?)`,
		issuer, subject, userID, unix(s.now()))
	return err
}

// CreateExternal makes an active account for someone the issuer vouches
// for: the address is already confirmed there, and the account has no
// password (an empty hash never verifies), so it signs in only through
// the issuer. Linked in the same transaction.
func (s *Store) CreateExternal(issuer, subject, email, displayName string, role Role) (*User, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := unix(s.now())
	res, err := tx.Exec(`INSERT INTO users (email, display_name, password_hash, role, status, created_at, activated_at)
		VALUES (?, ?, '', ?, 'active', ?, ?)`, email, displayName, string(role), now, now)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, ErrEmailTaken
		}
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO external_logins (issuer, subject, user_id, created_at) VALUES (?, ?, ?, ?)`, issuer, subject, id, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetByID(id)
}

// ClaimPendingExternal makes a pending (never confirmed) account active for
// the person the issuer vouches for, and forgets the password it was
// registered with: whoever registered it never proved the address, so that
// password must not open the confirmed owner's account.
func (s *Store) ClaimPendingExternal(id int64) error {
	return expectOne(s.db.Exec(`UPDATE users SET status = 'active', password_hash = '', activated_at = ?
		WHERE id = ? AND status = 'pending'`, unix(s.now()), id))
}
