package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"errors"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"time"

	"github.com/datum-cloud/scorecard/internal/auth"
	"github.com/datum-cloud/scorecard/internal/measure"
	"github.com/datum-cloud/scorecard/internal/store"
)

//go:generate ../../bin/vendor-assets

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const (
	csrfCookie = "scorecard_csrf"
	weekLayout = "2006-01-02"
)

type Refresher interface {
	RefreshWeek(ctx context.Context, weekStart time.Time) error
}

type Config struct {
	Store       store.Store
	Definitions []measure.Definition
	Refresher   Refresher
	FirstWeek   time.Time
	Weeks       int
	// Auth guards every route except /healthz and /static/. Nil disables
	// authentication and is for local development only.
	Auth *auth.Authenticator
	Now  func() time.Time
}

type Server struct {
	cfg     Config
	tmpl    *template.Template
	weeks   []time.Time
	handler http.Handler
}

func New(cfg Config) (*Server, error) {
	switch {
	case cfg.Store == nil:
		return nil, errors.New("web: store is required")
	case cfg.Refresher == nil:
		return nil, errors.New("web: refresher is required")
	case len(cfg.Definitions) == 0:
		return nil, errors.New("web: at least one definition is required")
	case cfg.FirstWeek.IsZero():
		return nil, errors.New("web: first week is required")
	case cfg.Weeks <= 0:
		return nil, errors.New("web: weeks must be positive")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.FirstWeek = measure.WeekStart(cfg.FirstWeek)

	tmpl, err := template.New("").Funcs(template.FuncMap{
		"isoDate": func(t time.Time) string { return t.Format(weekLayout) },
	}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}

	s := &Server{cfg: cfg, tmpl: tmpl, weeks: measure.QuarterWeeks(cfg.FirstWeek, cfg.Weeks)}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /refresh", s.refresh)
	mux.HandleFunc("GET /healthz", healthz)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	var handler http.Handler = mux
	if cfg.Auth != nil {
		cfg.Auth.Mount(mux)
		handler = cfg.Auth.Middleware(mux)
	}
	s.handler = withHeaders(handler)
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	csrf, err := csrfToken(w, r)
	if err != nil {
		http.Error(w, "could not start a session", http.StatusInternalServerError)
		return
	}
	rows, err := s.loadRows(r.Context(), s.weeks, csrf)
	if err != nil {
		log.Printf("web: load scorecard: %v", err)
		http.Error(w, "could not load the scorecard", http.StatusInternalServerError)
		return
	}
	data := pageData{Columns: s.columns(), Rows: rows}
	if s.cfg.Auth != nil {
		if email, err := s.cfg.Auth.SessionEmail(r); err == nil {
			data.User = email
		}
	}
	s.render(w, "page", data)
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	if !validCSRF(r) {
		http.Error(w, "invalid or missing CSRF token", http.StatusForbidden)
		return
	}
	week, err := time.Parse(weekLayout, r.URL.Query().Get("week"))
	if err != nil || !s.isScorecardWeek(week) {
		http.Error(w, "unknown week", http.StatusBadRequest)
		return
	}

	var refreshErr string
	if err := s.cfg.Refresher.RefreshWeek(r.Context(), week); err != nil {
		log.Printf("web: refresh week %s: %v", week.Format(weekLayout), err)
		refreshErr = "refresh failed; see server logs"
	}
	rows, err := s.loadRows(r.Context(), []time.Time{week}, csrfFromRequest(r))
	if err != nil || len(rows) != 1 {
		log.Printf("web: reload week %s: %v", week.Format(weekLayout), err)
		http.Error(w, "could not reload the week", http.StatusInternalServerError)
		return
	}
	rows[0].Error = refreshErr
	s.render(w, "row", rows[0])
}

func (s *Server) isScorecardWeek(t time.Time) bool {
	for _, w := range s.weeks {
		if w.Equal(t) {
			return true
		}
	}
	return false
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("web: render %s: %v", name, err)
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

// csrfToken returns the request's CSRF token, issuing one if none is set. The
// cookie is SameSite=Strict, so cross-site form posts never carry it.
func csrfToken(w http.ResponseWriter, r *http.Request) (string, error) {
	if t := csrfFromRequest(r); t != "" {
		return t, nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookie,
		Value:    token,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	return token, nil
}

func csrfFromRequest(r *http.Request) string {
	c, err := r.Cookie(csrfCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

func validCSRF(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	cookie := csrfFromRequest(r)
	form := r.PostFormValue("csrf")
	return cookie != "" && form != "" && subtle.ConstantTimeCompare([]byte(cookie), []byte(form)) == 1
}
