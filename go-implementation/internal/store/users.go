package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// BcryptCost is the password hashing cost (lowered in tests).
var BcryptCost = 12

// User is an application account. Admins manage accounts and see the
// global activity log; everyone can work with records.
type User struct {
	ID                 int64
	Username           string
	FirstName          string
	LastName           string
	Email              string
	PasswordHash       string
	IsAdmin            bool
	IsActive           bool
	MustChangePassword bool
	LastLogin          *time.Time
	CreatedAt          time.Time
	NRecords           int // records created (user list only)
}

// FullName is "First Last", or "" if neither is set.
func (u *User) FullName() string {
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

// DisplayName is the full name, falling back to the username.
func (u *User) DisplayName() string {
	if n := u.FullName(); n != "" {
		return n
	}
	return u.Username
}

// HashPassword returns a bcrypt hash.
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), BcryptCost)
	return string(b), err
}

// CheckPassword reports whether pw matches the user's hash.
func (u *User) CheckPassword(pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(pw)) == nil
}

var (
	dummyMu     sync.Mutex
	dummyHashes = map[int][]byte{}
)

// SpendPasswordCheck compares pw against a throwaway hash of the current
// cost, so a login for an unknown username takes as long as a real one and
// does not reveal which usernames exist.
func SpendPasswordCheck(pw string) {
	dummyMu.Lock()
	h, ok := dummyHashes[BcryptCost]
	if !ok {
		h, _ = bcrypt.GenerateFromPassword([]byte("not-a-real-password"), BcryptCost)
		dummyHashes[BcryptCost] = h
	}
	dummyMu.Unlock()
	bcrypt.CompareHashAndPassword(h, []byte(pw))
}

const userCols = `id, username, first_name, last_name, email, password_hash, is_admin, is_active, must_change_password, last_login, created_at`

type scanner interface{ Scan(...any) error }

func scanUser(row scanner, extra ...any) (*User, error) {
	var u User
	var last sql.NullInt64
	var created int64
	dest := append([]any{&u.ID, &u.Username, &u.FirstName, &u.LastName, &u.Email, &u.PasswordHash,
		&u.IsAdmin, &u.IsActive, &u.MustChangePassword, &last, &created}, extra...)
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if last.Valid {
		t := fromMS(last.Int64)
		u.LastLogin = &t
	}
	u.CreatedAt = fromMS(created)
	return &u, nil
}

// UserByID loads a user.
func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

// UserByUsername loads a user (case-insensitive).
func (s *Store) UserByUsername(ctx context.Context, username string) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE username = ?`, username))
}

// UsernameTaken reports whether another user (not exceptID) has this username.
func (s *Store) UsernameTaken(ctx context.Context, username string, exceptID int64) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username = ? AND id != ?`, username, exceptID).Scan(&n)
	return n > 0, err
}

// CountUsers returns the number of accounts.
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// CreateUser inserts u with the given plain-text password.
func (s *Store) CreateUser(ctx context.Context, u *User, password string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	u.PasswordHash = hash
	u.CreatedAt = Now()
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO users (username, first_name, last_name, email, password_hash, is_admin, is_active, must_change_password, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.Username, u.FirstName, u.LastName, u.Email, hash, u.IsAdmin, u.IsActive, u.MustChangePassword, ms(u.CreatedAt))
	if err != nil {
		return err
	}
	u.ID, err = res.LastInsertId()
	return err
}

// UpdateUser saves profile, role and status fields. Deactivated users lose
// their sessions immediately.
func (s *Store) UpdateUser(ctx context.Context, u *User) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET username = ?, first_name = ?, last_name = ?, email = ?, is_admin = ?, is_active = ? WHERE id = ?`,
			u.Username, u.FirstName, u.LastName, u.Email, u.IsAdmin, u.IsActive, u.ID); err != nil {
			return err
		}
		if !u.IsActive {
			_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, u.ID)
			return err
		}
		return nil
	})
}

// SetPassword stores a new password and ends the user's other sessions
// (keepSessionHash is the current session to keep, or "" to end all).
func (s *Store) SetPassword(ctx context.Context, userID int64, password string, mustChange bool, keepSessionHash string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, must_change_password = ? WHERE id = ?`,
			hash, mustChange, userID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, userID, keepSessionHash)
		return err
	})
}

// TouchLastLogin records a successful login.
func (s *Store) TouchLastLogin(ctx context.Context, userID int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE users SET last_login = ? WHERE id = ?`, ms(Now()), userID)
	return err
}

// DeleteUser removes an account. Their records and history stay (the
// foreign keys are set to NULL; history keeps the username).
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListUsers returns one page of users matching query, with record counts.
func (s *Store) ListUsers(ctx context.Context, query, pageParam string, size int) ([]*User, Page, error) {
	where, args := "", []any{}
	if query != "" {
		p := likePattern(query)
		where = ` WHERE username LIKE ? ESCAPE '\' OR first_name LIKE ? ESCAPE '\' OR last_name LIKE ? ESCAPE '\' OR email LIKE ? ESCAPE '\'`
		args = []any{p, p, p, p}
	}
	var count int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`+where, args...).Scan(&count); err != nil {
		return nil, Page{}, err
	}
	page := NewPage(pageParam, size, count)
	rows, err := s.DB.QueryContext(ctx,
		`SELECT `+userCols+`, (SELECT COUNT(*) FROM records r WHERE r.created_by = users.id)
		 FROM users`+where+` ORDER BY username LIMIT ? OFFSET ?`,
		append(args, page.Size, page.Offset())...)
	if err != nil {
		return nil, page, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		var n int
		u, err := scanUser(rows, &n)
		if err != nil {
			return nil, page, err
		}
		u.NRecords = n
		out = append(out, u)
	}
	return out, page, rows.Err()
}
