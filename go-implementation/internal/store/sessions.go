package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// Flash is a one-time message shown on the next page.
type Flash struct {
	Level string `json:"level"` // success, info, warning, danger
	Text  string `json:"text"`
}

// NewToken returns a random 256-bit token, hex encoded.
func NewToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// HashToken is how session tokens are stored, so a leaked database does not
// contain usable session cookies.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateSession starts a session for userID and returns the cookie token.
func (s *Store) CreateSession(ctx context.Context, userID int64, ttl time.Duration) (string, error) {
	token := NewToken()
	_, err := s.DB.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		HashToken(token), userID, ms(Now().Add(ttl)))
	return token, err
}

// SessionUser returns the active user owning a valid session token and
// slides the expiry forward.
func (s *Store) SessionUser(ctx context.Context, token string, ttl time.Duration) (*User, error) {
	h := HashToken(token)
	var userID, expires int64
	err := s.DB.QueryRowContext(ctx, `SELECT user_id, expires_at FROM sessions WHERE token_hash = ?`, h).Scan(&userID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	now := Now()
	if expires <= ms(now) {
		s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, h)
		return nil, ErrNotFound
	}
	u, err := s.UserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !u.IsActive {
		return nil, ErrNotFound
	}
	// Idle timeout: extend, but write at most once a minute.
	if newExp := ms(now.Add(ttl)); newExp-expires > 60_000 {
		s.DB.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, newExp, h)
	}
	return u, nil
}

// DeleteSession ends a session.
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, HashToken(token))
	return err
}

// PurgeExpiredSessions removes stale rows.
func (s *Store) PurgeExpiredSessions(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, ms(Now()))
	return err
}

// AddFlash queues a message for the session.
func (s *Store) AddFlash(ctx context.Context, token string, f Flash) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		var raw string
		h := HashToken(token)
		if err := tx.QueryRowContext(ctx, `SELECT flash FROM sessions WHERE token_hash = ?`, h).Scan(&raw); err != nil {
			return err
		}
		var list []Flash
		json.Unmarshal([]byte(raw), &list)
		list = append(list, f)
		b, _ := json.Marshal(list)
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET flash = ? WHERE token_hash = ?`, string(b), h)
		return err
	})
}

// PopFlashes returns and clears queued messages.
func (s *Store) PopFlashes(ctx context.Context, token string) []Flash {
	var list []Flash
	s.Tx(ctx, func(tx *sql.Tx) error {
		var raw string
		h := HashToken(token)
		if err := tx.QueryRowContext(ctx, `SELECT flash FROM sessions WHERE token_hash = ?`, h).Scan(&raw); err != nil {
			return err
		}
		if raw == "[]" {
			return nil
		}
		json.Unmarshal([]byte(raw), &list)
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET flash = '[]' WHERE token_hash = ?`, h)
		return err
	})
	return list
}
