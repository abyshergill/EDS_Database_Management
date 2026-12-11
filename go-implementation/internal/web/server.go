// Package web is the HTTP layer: routing, sessions, CSRF protection,
// templates and the request handlers.
package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/store"
)

// Config holds runtime settings.
type Config struct {
	SecureCookies    bool          // set when served over HTTPS (also enables HSTS)
	SessionTTL       time.Duration // idle timeout
	LoginMaxAttempts int           // per username; per IP it is 4x this
	LoginLockout     time.Duration
}

// DefaultConfig mirrors the Django version's defaults.
func DefaultConfig() Config {
	return Config{SessionTTL: time.Hour, LoginMaxAttempts: 5, LoginLockout: 15 * time.Minute}
}

// Server is the web application.
type Server struct {
	cfg      Config
	store    *store.Store
	media    *store.Media
	tmpl     *templates
	throttle *throttle
	mux      *http.ServeMux
}

const (
	sessionCookie = "eds_session"
	csrfCookie    = "eds_csrf"
	csrfField     = "csrf_token"
	maxBodySize   = 25 << 20 // two 10 MB images plus form fields
)

// New builds the server and its routes.
func New(cfg Config, st *store.Store, media *store.Media) (*Server, error) {
	t, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, store: st, media: media, tmpl: t,
		throttle: newThrottle(cfg.LoginMaxAttempts, cfg.LoginLockout), mux: http.NewServeMux()}
	s.routes()
	return s, nil
}

func (s *Server) routes() {
	m := s.mux
	m.Handle("GET /static/", staticHandler())
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/records/", http.StatusFound) })

	m.HandleFunc("GET /login/{$}", s.login)
	m.HandleFunc("POST /login/{$}", s.login)
	m.HandleFunc("POST /logout/{$}", s.logout)
	m.HandleFunc("GET /password/change/{$}", s.passwordChange)
	m.HandleFunc("POST /password/change/{$}", s.passwordChange)

	m.HandleFunc("GET /records/{$}", s.recordList)
	m.HandleFunc("GET /records/new/{$}", s.recordCreate)
	m.HandleFunc("POST /records/new/{$}", s.recordCreate)
	m.HandleFunc("GET /records/activity/{$}", s.admin(s.activityLog))
	m.HandleFunc("GET /records/{id}/{$}", s.recordDetail)
	m.HandleFunc("GET /records/{id}/edit/{$}", s.recordUpdate)
	m.HandleFunc("POST /records/{id}/edit/{$}", s.recordUpdate)
	m.HandleFunc("POST /records/{id}/delete/{$}", s.recordDelete)
	m.HandleFunc("GET /records/{id}/image/{kind}/{$}", s.recordImage)

	m.HandleFunc("GET /users/{$}", s.admin(s.userList))
	m.HandleFunc("GET /users/new/{$}", s.admin(s.userCreate))
	m.HandleFunc("POST /users/new/{$}", s.admin(s.userCreate))
	m.HandleFunc("GET /users/{id}/edit/{$}", s.admin(s.userUpdate))
	m.HandleFunc("POST /users/{id}/edit/{$}", s.admin(s.userUpdate))
	m.HandleFunc("GET /users/{id}/password/{$}", s.admin(s.userSetPassword))
	m.HandleFunc("POST /users/{id}/password/{$}", s.admin(s.userSetPassword))
	m.HandleFunc("POST /users/{id}/delete/{$}", s.admin(s.userDelete))

	m.HandleFunc("/", s.notFound) // anything else (there is no self-registration page)
}

// ServeHTTP applies the middleware chain: security headers → CSRF → login
// enforcement → routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	if s.cfg.SecureCookies {
		h.Set("Strict-Transport-Security", "max-age=3600")
	}

	ctx, ok := s.csrf(w, r)
	if !ok {
		return
	}
	r = r.WithContext(ctx)

	if user, token := s.currentUser(r); user != nil {
		ctx = context.WithValue(r.Context(), ctxUser, user)
		ctx = context.WithValue(ctx, ctxSession, token)
		r = r.WithContext(ctx)
	}
	if !isPublic(r.URL.Path) {
		user := userFrom(r)
		if user == nil {
			http.Redirect(w, r, "/login/?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		// Seeded accounts must pick their own password before doing anything else.
		if user.MustChangePassword && r.URL.Path != "/password/change/" && r.URL.Path != "/logout/" {
			http.Redirect(w, r, "/password/change/", http.StatusFound)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func isPublic(path string) bool {
	return path == "/login/" || strings.HasPrefix(path, "/static/")
}

type ctxKey int

const (
	ctxUser ctxKey = iota
	ctxSession
	ctxCSRF
)

func userFrom(r *http.Request) *store.User {
	u, _ := r.Context().Value(ctxUser).(*store.User)
	return u
}

func sessionFrom(r *http.Request) string {
	t, _ := r.Context().Value(ctxSession).(string)
	return t
}

func csrfFrom(r *http.Request) string {
	t, _ := r.Context().Value(ctxCSRF).(string)
	return t
}

func (s *Server) currentUser(r *http.Request) (*store.User, string) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, ""
	}
	u, err := s.store.SessionUser(r.Context(), c.Value, s.cfg.SessionTTL)
	if err != nil {
		return nil, ""
	}
	return u, c.Value
}

func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	// No Expires/Max-Age (except to delete): cookies end when the browser closes.
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode})
}

// csrf makes sure every visitor has a CSRF cookie and that every state
// changing request carries the same token in its form (double-submit), and,
// when the browser sends Origin, that it is this site.
func (s *Server) csrf(w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	token := ""
	if c, err := r.Cookie(csrfCookie); err == nil && len(c.Value) == 64 {
		token = c.Value
	}
	if token == "" {
		token = store.NewToken()
		s.setCookie(w, csrfCookie, token, 0)
	}
	ctx := context.WithValue(r.Context(), ctxCSRF, token)

	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return ctx, true
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	var err error
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		err = r.ParseMultipartForm(8 << 20)
	} else {
		err = r.ParseForm()
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "Request too large.", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Bad request.", http.StatusBadRequest)
		}
		return nil, false
	}
	sent := r.PostFormValue(csrfField)
	badOrigin := false
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		u, err := url.Parse(o)
		badOrigin = err != nil || !strings.EqualFold(u.Host, r.Host)
	}
	if badOrigin || subtle.ConstantTimeCompare([]byte(sent), []byte(token)) != 1 || sent == "" {
		slog.Warn("CSRF check failed", "path", r.URL.Path, "ip", clientIP(r), "bad_origin", badOrigin)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("403 Forbidden: CSRF verification failed. Reload the page and try again."))
		return nil, false
	}
	return ctx, true
}

// admin wraps a handler so only administrators reach it; others get 403.
func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if u := userFrom(r); u == nil || !u.IsAdmin {
			s.render(w, r, http.StatusForbidden, "error", "", errorPage{
				Title: "Access denied", Icon: "shield-lock", Heading: "Administrator access required",
				Text: "Your account does not have permission to view this page."})
			return
		}
		h(w, r)
	}
}

func (s *Server) flash(r *http.Request, level, text string) {
	if t := sessionFrom(r); t != "" {
		s.store.AddFlash(r.Context(), t, store.Flash{Level: level, Text: text})
	}
}

type errorPage struct{ Title, Icon, Heading, Text string }

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusNotFound, "error", "", errorPage{
		Title: "Not found", Icon: "question-circle", Heading: "Page not found",
		Text: "The page or record you are looking for does not exist (it may have been deleted)."})
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("request failed", "path", r.URL.Path, "err", err)
	http.Error(w, "Internal server error.", http.StatusInternalServerError)
}

func clientIP(r *http.Request) string {
	// RemoteAddr only: X-Forwarded-For can be forged by the client.
	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}
