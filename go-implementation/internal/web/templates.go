package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// assetVersion is a content hash appended to static URLs so browsers reload
// the CSS after it changes.
var assetVersion = func() string {
	h := sha256.New()
	fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := staticFS.ReadFile(p)
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:10]
}()

func staticHandler() http.Handler {
	sub, _ := fs.Sub(staticFS, "static")
	fileServer := http.StripPrefix("/static/", http.FileServerFS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") { // no directory listings
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fileServer.ServeHTTP(w, r)
	})
}

type templates struct {
	pages map[string]*template.Template
}

var fieldLabels = map[string]string{
	"component": "Component", "vhx_remark": "VHX remark", "eds_remark": "EDS remark",
	"remark": "Remark", "vhx_image": "VHX image", "eds_image": "EDS image",
}

var funcs = template.FuncMap{
	"initial": func(s string) string {
		r, _ := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError {
			return "?"
		}
		return string(unicode.ToUpper(r))
	},
	"date": func(t time.Time) string { return t.UTC().Format("Jan 2, 2006 15:04") },
	"isodate": func(t time.Time) string {
		return t.UTC().Format("2006-01-02 15:04:05 UTC")
	},
	"naturaltime": naturalTime,
	"intcomma":    intComma,
	"truncate": func(n int, s string) string {
		if utf8.RuneCountInString(s) <= n {
			return s
		}
		return string([]rune(s)[:n-1]) + "…"
	},
	"fieldLabel": func(f string) string {
		if l, ok := fieldLabels[f]; ok {
			return l
		}
		f = strings.ReplaceAll(f, "_", " ")
		return strings.ToUpper(f[:1]) + f[1:]
	},
	"deref": func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	},
	"orDefault": func(def, s string) string {
		if strings.TrimSpace(s) == "" {
			return def
		}
		return s
	},
	"plural": func(n int) string {
		if n == 1 {
			return ""
		}
		return "s"
	},
	"isImageField": func(f string) bool { return f == "vhx_image" || f == "eds_image" },
	"static":       func(p string) string { return "/static/" + p + "?v=" + assetVersion },
	"pageURL": func(q url.Values, n int) string {
		v := url.Values{}
		for k, vals := range q {
			v[k] = vals
		}
		v.Set("page", strconv.Itoa(n))
		return "?" + v.Encode()
	},
	"selected": func(a, b string) bool { return a == b },
	"dict": func(kv ...any) (map[string]any, error) {
		if len(kv)%2 != 0 {
			return nil, fmt.Errorf("dict: odd number of arguments")
		}
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			k, ok := kv[i].(string)
			if !ok {
				return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
			}
			m[k] = kv[i+1]
		}
		return m, nil
	},
	"errs":    func(f *form, field string) []string { return f.Errors[field] },
	"actions": func() [][2]string { return store.Actions },
}

func parseTemplates() (*templates, error) {
	t := &templates{pages: map[string]*template.Template{}}
	base, err := template.New("base.html").Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/partials.html")
	if err != nil {
		return nil, err
	}
	entries, _ := fs.Glob(templateFS, "templates/*.html")
	for _, p := range entries {
		name := strings.TrimSuffix(strings.TrimPrefix(p, "templates/"), ".html")
		if name == "base" || name == "partials" {
			continue
		}
		clone, _ := base.Clone()
		if _, err := clone.ParseFS(templateFS, p); err != nil {
			return nil, fmt.Errorf("template %s: %w", p, err)
		}
		t.pages[name] = clone
	}
	return t, nil
}

// view is what every template receives.
type view struct {
	User    *store.User
	CSRF    string
	Flashes []store.Flash
	Nav     string     // active sidebar entry
	Query   url.Values // current query string (pagination links)
	Data    any        // page-specific data
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, page, nav string, data any) {
	t, ok := s.tmpl.pages[page]
	if !ok {
		s.serverError(w, r, fmt.Errorf("unknown template %q", page))
		return
	}
	v := view{User: userFrom(r), CSRF: csrfFrom(r), Nav: nav, Query: r.URL.Query(), Data: data}
	if tok := sessionFrom(r); tok != "" {
		v.Flashes = s.store.PopFlashes(r.Context(), tok)
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "base.html", v); err != nil {
		slog.Error("render", "page", page, "err", err)
		http.Error(w, "Internal server error.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

func naturalTime(v any) string {
	var t time.Time
	switch x := v.(type) {
	case time.Time:
		t = x
	case *time.Time:
		if x == nil {
			return "Never"
		}
		t = *x
	default:
		return ""
	}
	d := store.Now().Sub(t)
	unit := func(n int64, name string) string {
		if n == 1 {
			return fmt.Sprintf("1 %s ago", name)
		}
		return fmt.Sprintf("%d %ss ago", n, name)
	}
	switch {
	case d < 0:
		return "just now"
	case d < 10*time.Second:
		return "now"
	case d < time.Minute:
		return unit(int64(d/time.Second), "second")
	case d < time.Hour:
		return unit(int64(d/time.Minute), "minute")
	case d < 24*time.Hour:
		return unit(int64(d/time.Hour), "hour")
	case d < 30*24*time.Hour:
		return unit(int64(d/(24*time.Hour)), "day")
	case d < 365*24*time.Hour:
		return unit(int64(d/(30*24*time.Hour)), "month")
	default:
		return unit(int64(d/(365*24*time.Hour)), "year")
	}
}

func intComma(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}
