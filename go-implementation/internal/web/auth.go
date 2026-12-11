package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/store"
)

// ---------- Brute-force protection ----------

// throttle counts failed logins per username and per client IP. Once a
// counter reaches its limit, further attempts are refused without checking
// the password until the lockout has passed since the last failure. The IP
// limit is 4x looser so a shared office IP isn't locked out by one person.
// Counters live in memory: run one process, or they are per process.
type throttle struct {
	mu      sync.Mutex
	max     int
	lockout time.Duration
	fails   map[string]*failCount
}

type failCount struct {
	n    int
	last time.Time
}

func newThrottle(max int, lockout time.Duration) *throttle {
	return &throttle{max: max, lockout: lockout, fails: map[string]*failCount{}}
}

func userKey(username string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username))))
	return "user:" + hex.EncodeToString(sum[:])
}

func (t *throttle) keys(username, ip string) []string {
	k := []string{userKey(username)}
	if ip != "" {
		k = append(k, "ip:"+ip)
	}
	return k
}

func (t *throttle) limit(key string) int {
	if strings.HasPrefix(key, "ip:") {
		return t.max * 4
	}
	return t.max
}

func (t *throttle) locked(username, ip string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for _, k := range t.keys(username, ip) {
		if f := t.fails[k]; f != nil {
			if now.Sub(f.last) >= t.lockout {
				delete(t.fails, k)
			} else if f.n >= t.limit(k) {
				return true
			}
		}
	}
	return false
}

func (t *throttle) fail(username, ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for _, k := range t.keys(username, ip) {
		f := t.fails[k]
		if f == nil || now.Sub(f.last) >= t.lockout {
			f = &failCount{}
			t.fails[k] = f
		}
		f.n++
		f.last = now
		if f.n == t.limit(k) {
			slog.Warn("login locked out", "key", strings.SplitN(k, ":", 2)[0], "failures", f.n, "ip", ip)
		}
	}
	if len(t.fails) > 10000 { // bound memory under a spraying attack
		for k, f := range t.fails {
			if now.Sub(f.last) >= t.lockout {
				delete(t.fails, k)
			}
		}
	}
}

func (t *throttle) reset(username string) {
	t.mu.Lock()
	delete(t.fails, userKey(username))
	t.mu.Unlock()
}

// ---------- Forms ----------

// form collects submitted values and validation errors for re-display.
type form struct {
	Values   map[string]string
	Checked  map[string]bool
	Errors   map[string][]string
	NonField []string
}

func newForm() *form {
	return &form{Values: map[string]string{}, Checked: map[string]bool{}, Errors: map[string][]string{}}
}

func (f *form) add(field, msg string) {
	if field == "" {
		f.NonField = append(f.NonField, msg)
	} else {
		f.Errors[field] = append(f.Errors[field], msg)
	}
}

func (f *form) Valid() bool { return len(f.Errors) == 0 && len(f.NonField) == 0 }

// ---------- Login / logout ----------

const (
	msgBadLogin = "Please enter a correct username and password. Note that both fields may be case-sensitive."
	msgLocked   = "Too many failed login attempts. Please try again later or contact your administrator."
)

// safeNext only allows same-site relative paths (no open redirects).
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.HasPrefix(next, `/\`) || strings.ContainsAny(next, "\r\n\t") {
		return "/records/"
	}
	return next
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	next := r.FormValue("next")
	if userFrom(r) != nil {
		http.Redirect(w, r, safeNext(next), http.StatusFound)
		return
	}
	f := newForm()
	if r.Method == http.MethodPost {
		username := strings.TrimSpace(r.PostFormValue("username"))
		password := r.PostFormValue("password")
		f.Values["username"] = username
		ip := clientIP(r)
		switch {
		case username == "" || password == "":
			f.add("", msgBadLogin)
		case s.throttle.locked(username, ip):
			// Refused before the password is checked, so guesses during a lockout are useless.
			f.add("", msgLocked)
		default:
			u, err := s.store.UserByUsername(r.Context(), username)
			ok := false
			if err == nil {
				ok = u.CheckPassword(password) && u.IsActive
			} else {
				store.SpendPasswordCheck(password)
			}
			if !ok {
				s.throttle.fail(username, ip)
				slog.Warn("failed login", "username", username, "ip", ip)
				f.add("", msgBadLogin)
				break
			}
			s.throttle.reset(username)
			token, err := s.store.CreateSession(r.Context(), u.ID, s.cfg.SessionTTL)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			s.store.TouchLastLogin(r.Context(), u.ID)
			s.setCookie(w, sessionCookie, token, 0)
			s.setCookie(w, csrfCookie, store.NewToken(), 0) // rotate CSRF token on login
			slog.Info("login", "username", u.Username, "ip", ip)
			dest := safeNext(next)
			if u.MustChangePassword {
				s.store.AddFlash(r.Context(), token, store.Flash{Level: "warning",
					Text: "Welcome! Please choose a new password before continuing."})
				dest = "/password/change/"
			}
			http.Redirect(w, r, dest, http.StatusFound)
			return
		}
	}
	s.render(w, r, http.StatusOK, "login", "", struct {
		Form *form
		Next string
	}{f, next})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if tok := sessionFrom(r); tok != "" {
		s.store.DeleteSession(r.Context(), tok)
		slog.Info("logout", "username", userFrom(r).Username)
	}
	s.setCookie(w, sessionCookie, "", -1)
	http.Redirect(w, r, "/login/", http.StatusFound)
}

func (s *Server) passwordChange(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	f := newForm()
	if r.Method == http.MethodPost {
		old, p1, p2 := r.PostFormValue("old_password"), r.PostFormValue("new_password1"), r.PostFormValue("new_password2")
		if !u.CheckPassword(old) {
			f.add("old_password", "Your old password was entered incorrectly. Please enter it again.")
		}
		validateNewPassword(f, u, p1, p2)
		if f.Valid() && p1 == old {
			f.add("new_password1", "The new password must be different from the current one.")
		}
		if f.Valid() {
			if err := s.store.SetPassword(r.Context(), u.ID, p1, false, store.HashToken(sessionFrom(r))); err != nil {
				s.serverError(w, r, err)
				return
			}
			slog.Info("password changed", "username", u.Username)
			s.flash(r, "success", "Your password has been changed.")
			http.Redirect(w, r, "/records/", http.StatusFound)
			return
		}
	}
	s.render(w, r, http.StatusOK, "password_change", "", struct{ Form *form }{f})
}

// ---------- Password rules (same as Django's default validators) ----------

var commonPasswords = func() map[string]bool {
	m := map[string]bool{}
	for _, p := range strings.Fields(`password password1 password12 password123 password1234 passw0rd p@ssw0rd p@ssword
		12345678 123456789 1234567890 0123456789 87654321 11111111 00000000 12341234 11223344 iloveyou princess
		qwerty qwertyui qwertyuiop qwerty123 qwerty12 1q2w3e4r 1q2w3e4r5t q1w2e3r4 qazwsxedc zaq12wsx asdfghjk
		asdfasdf abcd1234 abc12345 abcdefgh letmein letmein1 welcome welcome1 welcome123 sunshine football
		baseball superman batman trustno1 dragon monkey123 master123 starwars whatever freedom mustang shadow
		michael jennifer computer internet admin123 administrator changeme changeme123 secret123 test1234
		testtest default guest123 login123 access14 charlie1 1qaz2wsx 123qwe123 aa123456 zxcvbnm zxcvbnm1
		11111111 22222222 88888888 99999999 123123123 696969 bigdaddy pokemon pokemon1 hello123 summer2024
		winter2024 spring2024 autumn2024 summer2025 winter2025 summer2026 winter2026 company1 company123`) {
		m[p] = true
	}
	return m
}()

var nonWord = regexp.MustCompile(`\W+`)

// similarity is difflib.SequenceMatcher.ratio() without the junk heuristic.
func similarity(a, b string) float64 {
	if len(a)+len(b) == 0 {
		return 1
	}
	var matches func(a, b string) int
	matches = func(a, b string) int {
		best, ai, bi := 0, 0, 0
		for i := range a {
			for j := range b {
				k := 0
				for i+k < len(a) && j+k < len(b) && a[i+k] == b[j+k] {
					k++
				}
				if k > best {
					best, ai, bi = k, i, j
				}
			}
		}
		if best == 0 {
			return 0
		}
		return best + matches(a[:ai], b[:bi]) + matches(a[ai+best:], b[bi+best:])
	}
	return 2 * float64(matches(a, b)) / float64(len(a)+len(b))
}

// validateNewPassword checks p1/p2 and adds errors to the new_password fields.
func validateNewPassword(f *form, u *store.User, p1, p2 string) {
	validatePasswordPair(f, u, p1, p2, "new_password1", "new_password2")
}

func validatePasswordPair(f *form, u *store.User, p1, p2, field1, field2 string) {
	if p1 == "" {
		f.add(field1, "This field is required.")
		return
	}
	if p2 == "" {
		f.add(field2, "This field is required.")
		return
	}
	if p1 != p2 {
		f.add(field2, "The two password fields didn’t match.")
		return
	}
	for _, e := range passwordProblems(u, p1) {
		f.add(field2, e)
	}
}

func passwordProblems(u *store.User, pw string) []string {
	var errs []string
	lower := strings.ToLower(pw)
	if u != nil && len(pw) <= 256 { // the similarity check is quadratic; long passwords are not "similar"
	attrs:
		for _, attr := range []struct{ label, value string }{
			{"username", u.Username}, {"first name", u.FirstName}, {"last name", u.LastName}, {"email address", u.Email},
		} {
			if attr.value == "" {
				continue
			}
			v := strings.ToLower(attr.value)
			for _, part := range append([]string{v}, nonWord.Split(v, -1)...) {
				if part != "" && similarity(lower, part) >= 0.7 {
					errs = append(errs, fmt.Sprintf("The password is too similar to the %s.", attr.label))
					continue attrs
				}
			}
		}
	}
	if len([]rune(pw)) < 8 {
		errs = append(errs, "This password is too short. It must contain at least 8 characters.")
	}
	if commonPasswords[lower] {
		errs = append(errs, "This password is too common.")
	}
	if strings.Trim(pw, "0123456789") == "" {
		errs = append(errs, "This password is entirely numeric.")
	}
	return errs
}
