package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

// Record is one EDS analysis entry: a component with a VHX microscopy image,
// an EDS spectrum image and remarks. Image fields hold paths relative to the
// media directory ("" = no image).
type Record struct {
	ID         int64
	Component  string
	VHXImage   string
	VHXRemark  string
	EDSImage   string
	EDSRemark  string
	Remark     string
	CreatedBy  *int64
	ModifiedBy *int64
	CreatedAt  time.Time
	ModifiedAt time.Time

	CreatedByName  string // "" if the user was deleted
	ModifiedByName string
}

// History actions.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
	ActionDelete = "delete"
)

// Actions lists (value, label) pairs for filters.
var Actions = [][2]string{{ActionCreate, "Created"}, {ActionUpdate, "Updated"}, {ActionDelete, "Deleted"}}

// Change is one changed field in a history entry. Old/New are nil when not
// applicable; image changes are recorded as "uploaded", "replaced" or "removed".
type Change struct {
	Field string  `json:"field"`
	Old   *string `json:"old"`
	New   *string `json:"new"`
}

// HistoryEntry is an audit-trail row. It stays readable after the record or
// the user is deleted, because record_ref, component and username are copies.
type HistoryEntry struct {
	ID        int64
	RecordID  *int64
	RecordRef int64
	Component string
	Action    string
	UserID    *int64
	Username  string
	Timestamp time.Time
	Changes   []Change
}

// ActionLabel is the display name of the action.
func (h *HistoryEntry) ActionLabel() string {
	for _, a := range Actions {
		if a[0] == h.Action {
			return a[1]
		}
	}
	return h.Action
}

// Snapshot is the tracked state of a record before a change.
type Snapshot struct {
	Component, VHXRemark, EDSRemark, Remark, VHXImage, EDSImage string
}

// Snap captures the tracked fields of r.
func (r *Record) Snap() Snapshot {
	return Snapshot{r.Component, r.VHXRemark, r.EDSRemark, r.Remark, r.VHXImage, r.EDSImage}
}

func (s Snapshot) text() [][2]string {
	return [][2]string{{"component", s.Component}, {"vhx_remark", s.VHXRemark}, {"eds_remark", s.EDSRemark}, {"remark", s.Remark}}
}

func (s Snapshot) images() [][2]string {
	return [][2]string{{"vhx_image", s.VHXImage}, {"eds_image", s.EDSImage}}
}

func sp(s string) *string { return &s }

const recordCols = `r.id, r.component, r.vhx_image, r.vhx_remark, r.eds_image, r.eds_remark, r.remark,
	r.created_by, r.modified_by, r.created_at, r.modified_at, COALESCE(cu.username, ''), COALESCE(mu.username, '')`

const recordFrom = ` FROM records r LEFT JOIN users cu ON cu.id = r.created_by LEFT JOIN users mu ON mu.id = r.modified_by`

func scanRecord(row scanner) (*Record, error) {
	var r Record
	var cb, mb sql.NullInt64
	var ca, ma int64
	err := row.Scan(&r.ID, &r.Component, &r.VHXImage, &r.VHXRemark, &r.EDSImage, &r.EDSRemark, &r.Remark,
		&cb, &mb, &ca, &ma, &r.CreatedByName, &r.ModifiedByName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if cb.Valid {
		r.CreatedBy = &cb.Int64
	}
	if mb.Valid {
		r.ModifiedBy = &mb.Int64
	}
	r.CreatedAt, r.ModifiedAt = fromMS(ca), fromMS(ma)
	return &r, nil
}

// RecordByID loads one record.
func (s *Store) RecordByID(ctx context.Context, id int64) (*Record, error) {
	return scanRecord(s.DB.QueryRowContext(ctx, `SELECT `+recordCols+recordFrom+` WHERE r.id = ?`, id))
}

// ListRecords returns a page of records (newest first) matching query in the
// component or any remark.
func (s *Store) ListRecords(ctx context.Context, query, pageParam string, size int) ([]*Record, Page, error) {
	where, args := "", []any{}
	if query != "" {
		p := likePattern(query)
		where = ` WHERE r.component LIKE ? ESCAPE '\' OR r.remark LIKE ? ESCAPE '\' OR r.vhx_remark LIKE ? ESCAPE '\' OR r.eds_remark LIKE ? ESCAPE '\'`
		args = []any{p, p, p, p}
	}
	var count int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM records r`+where, args...).Scan(&count); err != nil {
		return nil, Page{}, err
	}
	page := NewPage(pageParam, size, count)
	rows, err := s.DB.QueryContext(ctx, `SELECT `+recordCols+recordFrom+where+` ORDER BY r.created_at DESC, r.id DESC LIMIT ? OFFSET ?`,
		append(args, page.Size, page.Offset())...)
	if err != nil {
		return nil, page, err
	}
	defer rows.Close()
	var out []*Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, page, err
		}
		out = append(out, r)
	}
	return out, page, rows.Err()
}

// Stats are the dashboard counters on the record list.
type Stats struct {
	Total, ThisWeek, WithImages, ChangesWeek int
}

// RecordStats computes the dashboard counters.
func (s *Store) RecordStats(ctx context.Context) (Stats, error) {
	var st Stats
	weekAgo := ms(Now().Add(-7 * 24 * time.Hour))
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM records),
		(SELECT COUNT(*) FROM records WHERE created_at >= ?),
		(SELECT COUNT(*) FROM records WHERE vhx_image != '' OR eds_image != ''),
		(SELECT COUNT(*) FROM record_history WHERE timestamp >= ?)`, weekAgo, weekAgo).
		Scan(&st.Total, &st.ThisWeek, &st.WithImages, &st.ChangesWeek)
	return st, err
}

func insertHistory(ctx context.Context, tx *sql.Tx, r *Record, action string, user *User, username string, changes []Change, ts time.Time) error {
	if changes == nil {
		changes = []Change{}
	}
	b, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	var recordID any = r.ID
	if action == ActionDelete {
		recordID = nil
	}
	var userID any
	if user != nil {
		userID, username = user.ID, user.Username
	} else if username == "" {
		username = "system"
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO record_history (record_id, record_ref, component, action, user_id, username, timestamp, changes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		recordID, r.ID, r.Component, action, userID, username, ms(ts), string(b))
	if err == nil {
		fields := make([]string, len(changes))
		for i, c := range changes {
			fields[i] = c.Field
		}
		slog.Info("record change", "record", r.ID, "component", r.Component, "action", action, "user", username, "fields", fields)
	}
	return err
}

// CreateRecord inserts r and logs a "create" history entry in the same
// transaction. user may be nil for imports/seeding (then username is used).
func (s *Store) CreateRecord(ctx context.Context, r *Record, user *User) error {
	return s.createRecord(ctx, r, user, "", nil)
}

// createRecord inserts r; with user == nil, history is attributed to username.
func (s *Store) createRecord(ctx context.Context, r *Record, user *User, username string, extra []Change) error {
	now := Now()
	r.CreatedAt, r.ModifiedAt = now, now
	if user != nil {
		r.CreatedBy, r.ModifiedBy = &user.ID, &user.ID
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO records (component, vhx_image, vhx_remark, eds_image, eds_remark, remark, created_by, modified_by, created_at, modified_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.Component, r.VHXImage, r.VHXRemark, r.EDSImage, r.EDSRemark, r.Remark, r.CreatedBy, r.ModifiedBy, ms(now), ms(now))
		if err != nil {
			return err
		}
		if r.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		var changes []Change
		snap := r.Snap()
		for _, f := range snap.text() {
			if f[1] != "" {
				changes = append(changes, Change{Field: f[0], New: sp(f[1])})
			}
		}
		for _, f := range snap.images() {
			if f[1] != "" {
				changes = append(changes, Change{Field: f[0], New: sp("uploaded")})
			}
		}
		return insertHistory(ctx, tx, r, ActionCreate, user, username, append(changes, extra...), now)
	})
}

// UpdateRecord saves r. Only fields that differ from before are logged; if
// nothing changed, nothing is written and changed is false.
func (s *Store) UpdateRecord(ctx context.Context, r *Record, before Snapshot, user *User) (changed bool, err error) {
	after := r.Snap()
	var changes []Change
	bt, at := before.text(), after.text()
	for i := range bt {
		if bt[i][1] != at[i][1] {
			changes = append(changes, Change{Field: bt[i][0], Old: sp(bt[i][1]), New: sp(at[i][1])})
		}
	}
	bi, ai := before.images(), after.images()
	for i := range bi {
		if bi[i][1] == ai[i][1] {
			continue
		}
		what := "replaced"
		if ai[i][1] == "" {
			what = "removed"
		} else if bi[i][1] == "" {
			what = "uploaded"
		}
		changes = append(changes, Change{Field: bi[i][0], New: sp(what)})
	}
	if len(changes) == 0 {
		return false, nil
	}
	now := Now()
	r.ModifiedAt, r.ModifiedBy = now, &user.ID
	err = s.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE records SET component = ?, vhx_image = ?, vhx_remark = ?, eds_image = ?, eds_remark = ?, remark = ?,
			 modified_by = ?, modified_at = ? WHERE id = ?`,
			r.Component, r.VHXImage, r.VHXRemark, r.EDSImage, r.EDSRemark, r.Remark, user.ID, ms(now), r.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return insertHistory(ctx, tx, r, ActionUpdate, user, "", changes, now)
	})
	return err == nil, err
}

// DeleteRecord removes r and logs its last values.
func (s *Store) DeleteRecord(ctx context.Context, r *Record, user *User) error {
	var changes []Change
	for _, f := range r.Snap().text() {
		if f[1] != "" {
			changes = append(changes, Change{Field: f[0], Old: sp(f[1])})
		}
	}
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if err := insertHistory(ctx, tx, r, ActionDelete, user, "", changes, Now()); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM records WHERE id = ?`, r.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

const historyCols = `id, record_id, record_ref, component, action, user_id, username, timestamp, changes`

func scanHistory(rows *sql.Rows) ([]*HistoryEntry, error) {
	defer rows.Close()
	var out []*HistoryEntry
	for rows.Next() {
		var h HistoryEntry
		var rid, uid sql.NullInt64
		var ts int64
		var raw string
		if err := rows.Scan(&h.ID, &rid, &h.RecordRef, &h.Component, &h.Action, &uid, &h.Username, &ts, &raw); err != nil {
			return nil, err
		}
		if rid.Valid {
			h.RecordID = &rid.Int64
		}
		if uid.Valid {
			h.UserID = &uid.Int64
		}
		h.Timestamp = fromMS(ts)
		json.Unmarshal([]byte(raw), &h.Changes)
		out = append(out, &h)
	}
	return out, rows.Err()
}

// RecordHistory returns every entry for a record id, newest first.
func (s *Store) RecordHistory(ctx context.Context, recordRef int64) ([]*HistoryEntry, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+historyCols+` FROM record_history WHERE record_ref = ? ORDER BY timestamp DESC, id DESC`, recordRef)
	if err != nil {
		return nil, err
	}
	return scanHistory(rows)
}

// ActivityFilter narrows the global activity log.
type ActivityFilter struct {
	Action, User, Component string
}

// Activity returns a page of history entries across all records.
func (s *Store) Activity(ctx context.Context, f ActivityFilter, pageParam string, size int) ([]*HistoryEntry, Page, error) {
	where, args := " WHERE 1=1", []any{}
	for _, a := range Actions {
		if f.Action == a[0] {
			where += ` AND action = ?`
			args = append(args, f.Action)
		}
	}
	if f.User != "" {
		where += ` AND username LIKE ? ESCAPE '\'`
		args = append(args, likePattern(f.User))
	}
	if f.Component != "" {
		where += ` AND component LIKE ? ESCAPE '\'`
		args = append(args, likePattern(f.Component))
	}
	var count int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_history`+where, args...).Scan(&count); err != nil {
		return nil, Page{}, err
	}
	page := NewPage(pageParam, size, count)
	rows, err := s.DB.QueryContext(ctx, `SELECT `+historyCols+` FROM record_history`+where+` ORDER BY timestamp DESC, id DESC LIMIT ? OFFSET ?`,
		append(args, page.Size, page.Offset())...)
	if err != nil {
		return nil, page, err
	}
	entries, err := scanHistory(rows)
	return entries, page, err
}

// UserActivity is a username with its number of history entries.
type UserActivity struct {
	Username string
	N        int
}

// TopUsers returns the most active users in the history log.
func (s *Store) TopUsers(ctx context.Context, limit int) ([]UserActivity, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT username, COUNT(*) AS n FROM record_history GROUP BY username ORDER BY n DESC, username LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserActivity
	for rows.Next() {
		var u UserActivity
		if err := rows.Scan(&u.Username, &u.N); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
