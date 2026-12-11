package web

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/store"
)

const pw = "S3cure-pass!"

func init() {
	store.BcryptCost = bcrypt.MinCost
	slog.SetDefault(slog.New(slog.DiscardHandler))
}

type env struct {
	t     *testing.T
	srv   *httptest.Server
	st    *store.Store
	media *store.Media
	admin *store.User
	alice *store.User
}

func setup(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	media := &store.Media{Dir: filepath.Join(dir, "media")}
	cfg := DefaultConfig()
	cfg.LoginMaxAttempts = 3
	h, err := New(cfg, st, media)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, srv: httptest.NewServer(h), st: st, media: media}
	t.Cleanup(e.srv.Close)
	e.admin = e.mkUser("root", true)
	e.alice = e.mkUser("alice", false)
	return e
}

func (e *env) mkUser(name string, admin bool) *store.User {
	u := &store.User{Username: name, IsAdmin: admin, IsActive: true}
	if err := e.st.CreateUser(context.Background(), u, pw); err != nil {
		e.t.Fatal(err)
	}
	return u
}

// client is a browser-like client with cookies that does not follow redirects.
type client struct {
	e  *env
	hc *http.Client
}

func (e *env) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{e: e, hc: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
}

func (c *client) csrf() string {
	u, _ := url.Parse(c.e.srv.URL)
	for _, ck := range c.hc.Jar.Cookies(u) {
		if ck.Name == csrfCookie {
			return ck.Value
		}
	}
	c.get("/login/") // first visit sets the cookie
	return c.csrf()
}

type resp struct {
	code int
	body string
	loc  string
	h    http.Header
}

func (c *client) do(req *http.Request) resp {
	c.e.t.Helper()
	r, err := c.hc.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return resp{code: r.StatusCode, body: string(b), loc: r.Header.Get("Location"), h: r.Header}
}

func (c *client) get(path string) resp {
	req, _ := http.NewRequest("GET", c.e.srv.URL+path, nil)
	return c.do(req)
}

// post sends a form with a valid CSRF token unless noToken is set.
func (c *client) post(path string, vals url.Values, noToken ...bool) resp {
	if vals == nil {
		vals = url.Values{}
	}
	if len(noToken) == 0 {
		vals.Set(csrfField, c.csrf())
	}
	req, _ := http.NewRequest("POST", c.e.srv.URL+path, strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(req)
}

func (c *client) postMultipart(path string, vals map[string]string, files map[string][]byte) resp {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField(csrfField, c.csrf())
	for k, v := range vals {
		mw.WriteField(k, v)
	}
	for field, data := range files {
		fw, _ := mw.CreateFormFile(field, field+".png")
		fw.Write(data)
	}
	mw.Close()
	req, _ := http.NewRequest("POST", c.e.srv.URL+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return c.do(req)
}

func (c *client) login(username, password string) resp {
	return c.post("/login/", url.Values{"username": {username}, "password": {password}})
}

func (e *env) loggedIn(u *store.User) *client {
	c := e.client()
	if r := c.login(u.Username, pw); r.code != http.StatusFound {
		e.t.Fatalf("login %s failed: %d", u.Username, r.code)
	}
	return c
}

func pngBytes() []byte {
	var buf bytes.Buffer
	png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	return buf.Bytes()
}

func (e *env) count(sql string, args ...any) int {
	var n int
	if err := e.st.DB.QueryRow(sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func expect(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

// ---------- Access control ----------

func TestEveryPageRequiresLogin(t *testing.T) {
	e := setup(t)
	c := e.client()
	for _, p := range []string{"/", "/records/", "/records/new/", "/records/1/", "/records/activity/", "/users/", "/users/new/", "/password/change/", "/records/1/image/vhx/"} {
		r := c.get(p)
		if p == "/" {
			expect(t, r.code == 302, "%s: %d", p, r.code)
			continue
		}
		expect(t, r.code == 302 && strings.HasPrefix(r.loc, "/login/?next="), "%s: %d %s", p, r.code, r.loc)
	}
}

func TestNoSelfRegistration(t *testing.T) {
	e := setup(t)
	expect(t, e.loggedIn(e.alice).get("/register/").code == 404, "register page should not exist")
	r := e.client().post("/users/new/", url.Values{"username": {"mallory"}, "password1": {"Very-long-pass-123"}, "password2": {"Very-long-pass-123"}})
	expect(t, r.code == 302 && strings.HasPrefix(r.loc, "/login/"), "anonymous create: %d", r.code)
	expect(t, e.count(`SELECT COUNT(*) FROM users WHERE username='mallory'`) == 0, "user created")
}

func TestNormalUserCannotManageUsers(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.alice)
	for _, p := range []string{"/users/", "/users/new/", "/users/1/edit/", "/users/1/password/", "/records/activity/"} {
		expect(t, c.get(p).code == 403, "%s should be 403", p)
	}
	expect(t, c.post("/users/new/", url.Values{"username": {"mallory"}, "password1": {"Very-long-pass-123"}, "password2": {"Very-long-pass-123"}}).code == 403, "create")
	expect(t, c.post("/users/2/edit/", url.Values{"username": {"alice"}, "is_admin": {"on"}, "is_active": {"on"}}).code == 403, "promote self")
	expect(t, c.post("/users/1/delete/", nil).code == 403, "delete")
	expect(t, c.post("/users/1/password/", url.Values{"new_password1": {"Another-pass-987"}, "new_password2": {"Another-pass-987"}}).code == 403, "reset")
	expect(t, e.count(`SELECT COUNT(*) FROM users WHERE is_admin=1`) == 1, "someone was promoted")
	body := c.get("/records/").body
	expect(t, !strings.Contains(body, `href="/users/"`) && !strings.Contains(body, `href="/records/activity/"`), "admin links shown to normal user")
}

func TestUserCanChangeOwnPassword(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.alice)
	r := c.post("/password/change/", url.Values{"old_password": {pw}, "new_password1": {"Brand-new-pass-42"}, "new_password2": {"Brand-new-pass-42"}})
	expect(t, r.code == 302 && r.loc == "/records/", "change: %d %s", r.code, r.loc)
	expect(t, c.get("/records/").code == 200, "current session should survive a password change")
	expect(t, e.client().login("alice", "Brand-new-pass-42").code == 302, "new password does not work")
}

// ---------- Admin user management ----------

func TestAdminUserManagement(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.admin)
	body := c.get("/records/").body
	expect(t, strings.Contains(body, `href="/users/"`) && strings.Contains(body, `href="/records/activity/"`), "admin links missing")

	r := c.post("/users/new/", url.Values{"username": {"carol"}, "first_name": {"Carol"}, "password1": {"Very-long-pass-123"}, "password2": {"Very-long-pass-123"}})
	expect(t, r.code == 302 && r.loc == "/users/", "create: %d %s", r.code, r.body)
	expect(t, e.client().login("carol", "Very-long-pass-123").code == 302, "carol cannot log in")
	expect(t, e.count(`SELECT is_admin FROM users WHERE username='carol'`) == 0, "carol should not be admin")

	c.post("/users/new/", url.Values{"username": {"dave"}, "is_admin": {"on"}, "password1": {"Very-long-pass-123"}, "password2": {"Very-long-pass-123"}})
	expect(t, e.count(`SELECT is_admin FROM users WHERE username='dave'`) == 1, "dave should be admin")

	for _, p := range [][2]string{{"123456", "123456"}, {"Very-long-pass-123", "Different-pass-456"}, {"password", "password"}} {
		r := c.post("/users/new/", url.Values{"username": {"eve"}, "password1": {p[0]}, "password2": {p[1]}})
		expect(t, r.code == 200, "weak password %q accepted", p[0])
	}
	expect(t, e.count(`SELECT COUNT(*) FROM users WHERE username='eve'`) == 0, "eve created")

	r = c.post("/users/new/", url.Values{"username": {"ALICE"}, "password1": {"Very-long-pass-123"}, "password2": {"Very-long-pass-123"}})
	expect(t, r.code == 200 && strings.Contains(r.body, "already exists"), "duplicate username accepted")

	// Promote + deactivate alice: she can no longer log in and her sessions end.
	ac := e.loggedIn(e.alice)
	r = c.post("/users/2/edit/", url.Values{"username": {"alice"}, "email": {"alice@example.com"}, "is_admin": {"on"}})
	expect(t, r.code == 302, "update: %d", r.code)
	expect(t, e.count(`SELECT is_admin FROM users WHERE id=2`) == 1 && e.count(`SELECT is_active FROM users WHERE id=2`) == 0, "not updated")
	expect(t, e.client().login("alice", pw).code == 200, "inactive user logged in")
	expect(t, ac.get("/records/").code == 302, "deactivated user's session still works")

	r = c.post("/users/2/password/", url.Values{"new_password1": {"Another-pass-987"}, "new_password2": {"Another-pass-987"}})
	expect(t, r.code == 302, "reset: %d", r.code)
	u, _ := e.st.UserByID(context.Background(), 2)
	expect(t, u.CheckPassword("Another-pass-987"), "password not reset")
}

func TestPasswordRules(t *testing.T) {
	u := &store.User{Username: "jonathan", Email: "jsmith@example.com"}
	cases := map[string]string{
		"jonathan1":         "too similar to the username",
		"jsmith12":          "too similar to the email address",
		"short1!":           "too short",
		"qwertyuiop":        "too common",
		"12345678901":       "entirely numeric",
		"Correct-Horse-917": "",
		"EdsAdmin#2026":     "",
	}
	for p, want := range cases {
		got := strings.Join(passwordProblems(u, p), " | ")
		if want == "" {
			expect(t, got == "", "%q rejected: %s", p, got)
		} else {
			expect(t, strings.Contains(got, want), "%q: want %q, got %q", p, want, got)
		}
	}
	for _, su := range store.SeedUsers {
		u := &store.User{Username: su.Username, FirstName: su.FirstName, LastName: su.LastName}
		expect(t, len(passwordProblems(u, su.Password)) == 0, "seed password for %s breaks the rules", su.Username)
	}
}

func TestAdminCannotLockThemselvesOut(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.admin)
	r := c.post("/users/1/edit/", url.Values{"username": {"root"}, "is_active": {"on"}})
	expect(t, r.code == 200 && strings.Contains(r.body, "cannot remove your own administrator rights"), "demote self")
	r = c.post("/users/1/edit/", url.Values{"username": {"root"}, "is_admin": {"on"}})
	expect(t, r.code == 200 && strings.Contains(r.body, "cannot deactivate your own account"), "deactivate self")
	c.post("/users/1/delete/", nil)
	expect(t, e.count(`SELECT COUNT(*) FROM users WHERE id=1 AND is_admin=1 AND is_active=1`) == 1, "admin changed")
}

func TestDeleteUserKeepsRecordsAndHistory(t *testing.T) {
	e := setup(t)
	e.loggedIn(e.alice).post("/records/new/", url.Values{"component": {"Kept"}})
	r := e.loggedIn(e.admin).post("/users/2/delete/", nil)
	expect(t, r.code == 302, "delete: %d", r.code)
	expect(t, e.count(`SELECT COUNT(*) FROM users WHERE id=2`) == 0, "user not deleted")
	expect(t, e.count(`SELECT COUNT(*) FROM records WHERE component='Kept' AND created_by IS NULL`) == 1, "record lost")
	expect(t, e.count(`SELECT COUNT(*) FROM record_history WHERE username='alice'`) == 1, "history lost")
	body := e.loggedIn(e.admin).get("/records/").body
	expect(t, strings.Contains(body, "(deleted user)"), "deleted creator not shown")
}

// ---------- Seed accounts ----------

func TestSeedAccountsMustChangePassword(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(filepath.Join(dir, "seed.db"))
	defer st.Close()
	media := &store.Media{Dir: filepath.Join(dir, "media")}
	if err := st.Seed(context.Background(), media); err != nil {
		t.Fatal(err)
	}
	h, _ := New(DefaultConfig(), st, media)
	e := &env{t: t, srv: httptest.NewServer(h), st: st, media: media}
	defer e.srv.Close()

	expect(t, e.count(`SELECT COUNT(*) FROM records`) == 3, "sample records not seeded")
	for _, su := range store.SeedUsers {
		c := e.client()
		r := c.login(su.Username, su.Password)
		expect(t, r.code == 302 && r.loc == "/password/change/", "%s: %d %s", su.Username, r.code, r.loc)
		expect(t, c.get("/records/").loc == "/password/change/", "not forced to change password")
		r = c.post("/password/change/", url.Values{"old_password": {su.Password}, "new_password1": {su.Password}, "new_password2": {su.Password}})
		expect(t, r.code == 200, "reusing the seed password was accepted")
		r = c.post("/password/change/", url.Values{"old_password": {su.Password}, "new_password1": {"Fresh-Pass-4567"}, "new_password2": {"Fresh-Pass-4567"}})
		expect(t, r.code == 302, "change failed: %d", r.code)
		expect(t, c.get("/records/").code == 200, "still blocked after change")
	}
	// Seeding again is a no-op.
	st.Seed(context.Background(), media)
	expect(t, e.count(`SELECT COUNT(*) FROM users`) == len(store.SeedUsers), "seeded twice")
}

// ---------- Records + history ----------

func TestRecordCRUDWithHistory(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.alice)

	r := c.postMultipart("/records/new/", map[string]string{"component": "  Housing A12 ", "remark": "first"},
		map[string][]byte{"vhx_image": pngBytes()})
	expect(t, r.code == 302 && r.loc == "/records/1/", "create: %d %s", r.code, r.loc)
	rec, _ := e.st.RecordByID(context.Background(), 1)
	expect(t, rec.Component == "Housing A12" && rec.VHXImage != "" && rec.EDSImage == "", "bad record %+v", rec)
	oldImage := rec.VHXImage
	_, err := os.Stat(filepath.Join(e.media.Dir, oldImage))
	expect(t, err == nil, "image not stored")

	// No-change save logs nothing.
	r = c.postMultipart("/records/1/edit/", map[string]string{"component": "Housing A12", "remark": "first"}, nil)
	expect(t, r.code == 302, "noop edit: %d", r.code)
	expect(t, e.count(`SELECT COUNT(*) FROM record_history WHERE action='update'`) == 0, "no-op update logged")

	// Change remark + replace image.
	c.postMultipart("/records/1/edit/", map[string]string{"component": "Housing A12", "remark": "second"},
		map[string][]byte{"vhx_image": pngBytes()})
	hist, _ := e.st.RecordHistory(context.Background(), 1)
	expect(t, len(hist) == 2 && hist[0].Action == "update", "history: %+v", hist)
	expect(t, len(hist[0].Changes) == 2, "changes: %+v", hist[0].Changes)
	expect(t, hist[0].Changes[0].Field == "remark" && *hist[0].Changes[0].Old == "first" && *hist[0].Changes[0].New == "second", "remark diff")
	expect(t, hist[0].Changes[1].Field == "vhx_image" && *hist[0].Changes[1].New == "replaced", "image diff")
	_, err = os.Stat(filepath.Join(e.media.Dir, oldImage))
	expect(t, os.IsNotExist(err), "replaced image file not removed")

	// Remove image.
	c.postMultipart("/records/1/edit/", map[string]string{"component": "Housing A12", "remark": "second", "remove_vhx_image": "on"}, nil)
	rec, _ = e.st.RecordByID(context.Background(), 1)
	expect(t, rec.VHXImage == "", "image not removed")

	detail := c.get("/records/1/").body
	expect(t, strings.Contains(detail, "removed") && strings.Contains(detail, "replaced"), "history not shown on detail page")

	// Delete keeps history readable.
	r = c.post("/records/1/delete/", nil)
	expect(t, r.code == 302 && r.loc == "/records/", "delete: %d", r.code)
	expect(t, e.count(`SELECT COUNT(*) FROM records`) == 0, "not deleted")
	expect(t, e.count(`SELECT COUNT(*) FROM record_history WHERE record_ref=1`) == 4, "history lost")
	expect(t, e.count(`SELECT COUNT(*) FROM record_history WHERE action='delete' AND username='alice' AND record_id IS NULL`) == 1, "delete not logged")
	act := e.loggedIn(e.admin).get("/records/activity/?action=delete").body
	expect(t, strings.Contains(act, "#1 Housing A12"), "deleted record missing from activity log")
	expect(t, c.get("/records/1/").code == 404, "deleted record still served")
}

func TestHistoryIsAppendOnly(t *testing.T) {
	e := setup(t)
	e.loggedIn(e.alice).post("/records/new/", url.Values{"component": {"Audit"}})
	_, err := e.st.DB.Exec(`DELETE FROM record_history`)
	expect(t, err != nil, "history row deleted")
	_, err = e.st.DB.Exec(`UPDATE record_history SET username='x'`)
	expect(t, err != nil, "history row modified")
}

func TestRecordValidation(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.alice)
	r := c.postMultipart("/records/new/", map[string]string{"component": "   "}, nil)
	expect(t, r.code == 200 && strings.Contains(r.body, "Component name is required."), "blank component accepted")

	r = c.postMultipart("/records/new/", map[string]string{"component": "X"}, map[string][]byte{"vhx_image": []byte("<svg onload=alert(1)>")})
	expect(t, r.code == 200 && strings.Contains(r.body, "Upload a valid image"), "fake image accepted")

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField(csrfField, c.csrf())
	mw.WriteField("component", "X")
	fw, _ := mw.CreateFormFile("eds_image", "evil.svg")
	fw.Write(pngBytes())
	mw.Close()
	req, _ := http.NewRequest("POST", e.srv.URL+"/records/new/", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	r = c.do(req)
	expect(t, r.code == 200 && strings.Contains(r.body, "Unsupported image type."), "svg extension accepted")
	expect(t, e.count(`SELECT COUNT(*) FROM records`) == 0, "invalid record saved")
}

func TestImageDownloadFilenameCannotInjectHeaders(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.admin)
	c.postMultipart("/records/new/", map[string]string{"component": "a\"\r\nSet-Cookie: pwned=1"}, map[string][]byte{"vhx_image": pngBytes()})
	r := c.get("/records/1/image/vhx/?download=1")
	expect(t, r.code == 200, "image: %d", r.code)
	expect(t, r.h.Get("Content-Type") == "image/png", "content type %q", r.h.Get("Content-Type"))
	cd := r.h.Get("Content-Disposition")
	expect(t, cd == `attachment; filename="a_Set-Cookie_pwned_1_VHX.png"`, "disposition %q", cd)
	for _, ck := range r.h.Values("Set-Cookie") {
		expect(t, !strings.Contains(ck, "pwned"), "header injected")
	}
	expect(t, c.get("/records/1/image/eds/").code == 404, "missing image served")
	expect(t, c.get("/records/1/image/../../etc/").code != 200, "traversal")
}

// ---------- Security ----------

func TestCSRFRequired(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.admin)
	c.post("/records/new/", url.Values{"component": {"Target"}})
	for _, p := range []string{"/records/new/", "/records/1/edit/", "/records/1/delete/", "/users/new/", "/users/2/delete/", "/logout/"} {
		r := c.post(p, url.Values{"component": {"Evil"}, "username": {"evil"}, "password1": {"Very-long-pass-1"}, "password2": {"Very-long-pass-1"}}, true)
		expect(t, r.code == 403, "%s without token: %d", p, r.code)
		r = c.post(p, url.Values{csrfField: {strings.Repeat("a", 64)}, "component": {"Evil"}}, true)
		expect(t, r.code == 403, "%s with wrong token: %d", p, r.code)
	}
	expect(t, e.count(`SELECT COUNT(*) FROM records WHERE component='Evil'`) == 0, "CSRF bypassed")
	expect(t, e.count(`SELECT COUNT(*) FROM users`) == 2, "CSRF bypassed for users")
	expect(t, e.client().post("/login/", url.Values{"username": {"root"}, "password": {pw}}, true).code == 403, "login without token")

	// Cross-origin request with a stolen token is still refused.
	vals := url.Values{csrfField: {c.csrf()}, "component": {"Evil"}}
	req, _ := http.NewRequest("POST", e.srv.URL+"/records/new/", strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example.com")
	expect(t, c.do(req).code == 403, "cross-origin POST accepted")
}

func TestBruteForceLockout(t *testing.T) {
	e := setup(t)
	c := e.client()
	for i := 0; i < 3; i++ {
		c.login("ALICE", "wrong")
	}
	r := c.login("alice", pw)
	expect(t, r.code == 200 && strings.Contains(r.body, "Too many failed login attempts"), "not locked: %d", r.code)
	expect(t, e.client().login("root", pw).code == 302, "other users must not be affected by a username lock")

	// Success resets the counter.
	e2 := setup(t)
	c = e2.client()
	c.login("alice", "wrong")
	c.login("alice", "wrong")
	expect(t, c.login("alice", pw).code == 302, "should log in before the limit")
	c = e2.client()
	c.login("alice", "wrong")
	c.login("alice", "wrong")
	expect(t, c.login("alice", pw).code == 302, "counter not reset after success")

	// Unknown usernames count too, and the IP is locked after spraying.
	e3 := setup(t)
	c = e3.client()
	for i := 0; i < 12; i++ {
		c.login("user"+string(rune('a'+i)), "x")
	}
	expect(t, strings.Contains(c.login("root", pw).body, "Too many failed login attempts"), "IP not locked after spraying")
}

func TestLockoutExpires(t *testing.T) {
	th := newThrottle(3, 50*time.Millisecond)
	for i := 0; i < 3; i++ {
		th.fail("alice", "1.2.3.4")
	}
	expect(t, th.locked("alice", "9.9.9.9"), "not locked from another IP")
	time.Sleep(60 * time.Millisecond)
	expect(t, !th.locked("alice", "1.2.3.4"), "lock did not expire")
}

func TestSQLInjectionPayloadsAreHarmless(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.admin)
	c.post("/records/new/", url.Values{"component": {"Secret part"}})
	c.get("/records/") // consume the "created" flash message
	payloads := []string{"' OR '1'='1", "'; DROP TABLE records; --", `" OR 1=1 --`, "%' UNION SELECT username, password_hash FROM users --", "%", "_"}
	for _, p := range payloads {
		r := c.get("/records/?q=" + url.QueryEscape(p))
		expect(t, r.code == 200 && !strings.Contains(r.body, "Secret part"), "search %q leaked", p)
		expect(t, c.get("/users/?q="+url.QueryEscape(p)).code == 200, "user search %q", p)
		expect(t, c.get("/records/activity/?q="+url.QueryEscape(p)+"&user="+url.QueryEscape(p)+"&action="+url.QueryEscape(p)).code == 200, "activity %q", p)
		expect(t, e.client().login(p, p).code == 200, "login injection %q", p)
	}
	c.post("/records/new/", url.Values{"component": {payloads[1]}})
	expect(t, e.count(`SELECT COUNT(*) FROM records WHERE component=?`, payloads[1]) == 1, "payload not stored literally")
	expect(t, e.count(`SELECT COUNT(*) FROM records`) == 2, "records table damaged")
}

func TestXSSIsEscaped(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.admin)
	xss := `<script>alert("x")</script><img src=x onerror=alert(1)>`
	r := c.post("/records/new/", url.Values{"component": {xss}, "remark": {xss}, "vhx_remark": {xss}})
	expect(t, r.code == 302, "create: %d", r.code)
	c.post("/records/1/edit/", url.Values{"component": {xss}, "remark": {"changed"}})
	for _, p := range []string{"/records/", "/records/1/", "/records/1/edit/", "/records/activity/"} {
		body := c.get(p).body
		expect(t, !strings.Contains(body, "<script>alert") && !strings.Contains(body, "<img src=x onerror"), "%s not escaped", p)
		expect(t, strings.Contains(body, "&lt;script&gt;"), "%s missing escaped text", p)
	}
}

func TestSecurityHeadersAndCookies(t *testing.T) {
	e := setup(t)
	r := e.client().get("/login/")
	expect(t, r.h.Get("X-Frame-Options") == "DENY", "XFO")
	expect(t, r.h.Get("X-Content-Type-Options") == "nosniff", "nosniff")
	expect(t, r.h.Get("Referrer-Policy") == "same-origin", "referrer")

	c := e.client()
	vals := url.Values{"username": {"root"}, "password": {pw}, csrfField: {c.csrf()}}
	req, _ := http.NewRequest("POST", e.srv.URL+"/login/", strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hr, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	hr.Body.Close()
	found := false
	for _, ck := range hr.Cookies() {
		if ck.Name == sessionCookie {
			found = true
			expect(t, ck.HttpOnly && ck.SameSite == http.SameSiteLaxMode, "session cookie flags: %+v", ck)
		}
	}
	expect(t, found, "no session cookie")
	expect(t, e.count(`SELECT COUNT(*) FROM sessions WHERE length(token_hash)=64`) == 1, "session token not stored hashed")
}

func TestOpenRedirectBlocked(t *testing.T) {
	for _, next := range []string{"https://evil.example.com/", "//evil.example.com/", `/\evil.example.com`} {
		e := setup(t)
		r := e.client().post("/login/", url.Values{"username": {"root"}, "password": {pw}, "next": {next}})
		expect(t, r.code == 302 && r.loc == "/records/", "next=%q redirected to %q", next, r.loc)
	}
	e := setup(t)
	r := e.client().post("/login/", url.Values{"username": {"root"}, "password": {pw}, "next": {"/records/new/"}})
	expect(t, r.loc == "/records/new/", "same-site next not followed: %q", r.loc)
}

func TestLogout(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.alice)
	expect(t, c.get("/logout/").code == 404, "logout must be POST-only")
	r := c.post("/logout/", nil)
	expect(t, r.code == 302 && r.loc == "/login/", "logout: %d", r.code)
	expect(t, c.get("/records/").code == 302, "still logged in after logout")
	expect(t, e.count(`SELECT COUNT(*) FROM sessions`) == 0, "session not deleted")
}

func TestPagination(t *testing.T) {
	e := setup(t)
	c := e.loggedIn(e.alice)
	for i := 0; i < 17; i++ {
		e.st.CreateRecord(context.Background(), &store.Record{Component: "Part"}, e.alice)
	}
	body := c.get("/records/?q=Part&page=2").body
	expect(t, strings.Contains(body, "Showing 16–17 of 17"), "page 2 summary missing")
	expect(t, strings.Contains(body, `href="?page=1&amp;q=Part"`), "pagination link lost the query")
	expect(t, c.get("/records/?page=999").code == 200 && c.get("/records/?page=abc").code == 200, "bad page param")
}
