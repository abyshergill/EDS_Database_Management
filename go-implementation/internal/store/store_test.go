package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestImportLegacy(t *testing.T) {
	BcryptCost = bcrypt.MinCost
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "eds.db")
	legacy, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	png, _ := encodePNG(micrograph(1))
	_, err = legacy.Exec(`CREATE TABLE eds (rowid INTEGER PRIMARY KEY AUTOINCREMENT, component TEXT NOT NULL,
		vhx_remark TEXT, vhx_data BLOB, eds_remark TEXT, eds_data BLOB, remark TEXT, created_by TEXT);
		INSERT INTO eds (component, vhx_remark, vhx_data, eds_remark, eds_data, remark, created_by)
		VALUES ('Part A', 'v', ?, 'e', X'00010203', 'r', 'alice'), ('  ', NULL, NULL, NULL, NULL, NULL, NULL)`, png)
	legacy.Close()
	if err != nil {
		t.Fatal(err)
	}

	st, err := Open(filepath.Join(dir, "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	alice := &User{Username: "alice", IsActive: true}
	st.CreateUser(ctx, alice, "Some-pass-123")
	media := &Media{Dir: filepath.Join(dir, "media")}

	res, err := st.ImportLegacy(ctx, legacyPath, media)
	if err != nil {
		t.Fatal(err)
	}
	if res.Imported != 2 || res.SkippedImages != 1 {
		t.Fatalf("result %+v", res)
	}
	a, _ := st.RecordByID(ctx, 1)
	if a.Component != "Part A" || a.VHXImage == "" || a.EDSImage != "" || a.CreatedBy == nil || *a.CreatedBy != alice.ID {
		t.Fatalf("record 1: %+v", a)
	}
	b, _ := st.RecordByID(ctx, 2)
	if b.Component != "Legacy #2" || b.CreatedBy != nil {
		t.Fatalf("record 2: %+v", b)
	}
	h, _ := st.RecordHistory(ctx, 2)
	if len(h) != 1 || h[0].Username != "legacy-import" || h[0].Changes[len(h[0].Changes)-1].Field != "imported_from" {
		t.Fatalf("history: %+v", h)
	}
	if _, err := st.ImportLegacy(ctx, filepath.Join(dir, "missing.db"), media); err == nil {
		t.Fatal("missing file accepted")
	}
}
