package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
)

// ImportResult summarises a legacy import.
type ImportResult struct {
	Imported, SkippedImages int
}

// ImportLegacy copies records and images from the desktop application's
// SQLite database (table "eds"). Desktop accounts are not imported: they used
// unsalted SHA-256 hashes. created_by is matched to a web user with the same
// username where one exists.
func (s *Store) ImportLegacy(ctx context.Context, path string, media *Media) (ImportResult, error) {
	var res ImportResult
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return res, fmt.Errorf("file not found: %s", path)
	}
	legacy, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return res, err
	}
	defer legacy.Close()

	rows, err := legacy.QueryContext(ctx,
		`SELECT rowid, component, vhx_remark, vhx_data, eds_remark, eds_data, remark, created_by FROM eds ORDER BY rowid`)
	if err != nil {
		return res, fmt.Errorf("could not read legacy table 'eds': %w", err)
	}
	type legacyRow struct {
		id                                               int64
		component, vhxRemark, edsRemark, remark, creator sql.NullString
		vhx, eds                                         []byte
	}
	var all []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.id, &r.component, &r.vhxRemark, &r.vhx, &r.edsRemark, &r.eds, &r.remark, &r.creator); err != nil {
			rows.Close()
			return res, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	for _, lr := range all {
		rec := &Record{
			Component: strings.TrimSpace(lr.component.String),
			VHXRemark: lr.vhxRemark.String,
			EDSRemark: lr.edsRemark.String,
			Remark:    lr.remark.String,
		}
		if rec.Component == "" {
			rec.Component = fmt.Sprintf("Legacy #%d", lr.id)
		}
		for _, img := range []struct {
			kind string
			data []byte
			dst  *string
		}{{"vhx", lr.vhx, &rec.VHXImage}, {"eds", lr.eds, &rec.EDSImage}} {
			if len(img.data) == 0 {
				continue
			}
			ext := DetectImageExt(img.data)
			if ext == "" {
				res.SkippedImages++
				continue
			}
			if *img.dst, err = media.Save(img.kind, ext, img.data); err != nil {
				return res, err
			}
		}
		var user *User
		username := lr.creator.String
		if username != "" {
			user, _ = s.UserByUsername(ctx, username)
		} else {
			username = "legacy-import"
		}
		note := fmt.Sprintf("desktop rowid %d", lr.id)
		if err := s.createRecord(ctx, rec, user, username, []Change{{Field: "imported_from", New: &note}}); err != nil {
			media.Delete(rec.VHXImage, rec.EDSImage)
			return res, err
		}
		res.Imported++
	}
	return res, nil
}
