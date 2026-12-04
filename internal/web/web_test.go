package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/datum-cloud/scorecard/internal/measure"
	"github.com/datum-cloud/scorecard/internal/store"
)

var (
	firstWeek = time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	now       = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
)

type fakeStore struct {
	results []measure.Result
	err     error
}

var _ store.Store = (*fakeStore)(nil)

func (f *fakeStore) Upsert(_ context.Context, r measure.Result) error {
	f.results = append(f.results, r)
	return nil
}

func (f *fakeStore) Range(_ context.Context, from, to time.Time) ([]measure.Result, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []measure.Result
	for _, r := range f.results {
		if !r.WeekStart.Before(from) && r.WeekStart.Before(to) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeStore) Close() error { return nil }

type fakeRefresher struct {
	weeks []time.Time
	err   error
}

func (f *fakeRefresher) RefreshWeek(_ context.Context, w time.Time) error {
	f.weeks = append(f.weeks, w)
	return f.err
}

var definitions = []measure.Definition{
	{Key: "uptime", Name: "Uptime", Unit: "%", Goal: 99.5, HasGoal: true, Direction: measure.HigherIsBetter},
	{Key: "latency", Name: "P95 latency", Unit: "ms", Goal: 200, HasGoal: true, Direction: measure.LowerIsBetter},
	{Key: "spend", Name: "Spend", Unit: "USD"},
}

func newFixture(t *testing.T, st *fakeStore, rf *fakeRefresher) *Server {
	t.Helper()
	if rf == nil {
		rf = &fakeRefresher{}
	}
	s, err := New(Config{
		Store:       st,
		Definitions: definitions,
		Refresher:   rf,
		FirstWeek:   firstWeek,
		Weeks:       10,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func seed() *fakeStore {
	oct5 := firstWeek
	oct12 := firstWeek.AddDate(0, 0, 7)
	return &fakeStore{results: []measure.Result{
		{Key: "uptime", WeekStart: oct5, Value: 99.9, Numerator: 999, Denominator: 1000,
			Query: "uptime_query", QueryVersion: 2, PulledAt: now},
		{Key: "latency", WeekStart: oct5, Value: 250, Query: "latency_query", PulledAt: now},
		{Key: "spend", WeekStart: oct5, Value: 12.5, Query: "spend_query", PulledAt: now},
		{Key: "uptime", WeekStart: oct12, Value: 99.1, Partial: true, Note: "3 of 7 days",
			Numerator: 3, Denominator: 4, Query: "uptime_query", PulledAt: now},
		{Key: "latency", WeekStart: oct12, Value: 150, Query: "latency_query", PulledAt: now},
		{Key: "uptime", WeekStart: firstWeek.AddDate(0, 0, 28), Value: 99.99, Query: "uptime_query", PulledAt: now},
	}}
}

func get(t *testing.T, h http.Handler, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func requireContains(t *testing.T, body string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(body, p) {
			t.Errorf("body missing %q", p)
		}
	}
}

func TestIndexRendersTable(t *testing.T) {
	s := newFixture(t, seed(), nil)
	rec := get(t, s, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	requireContains(t, body,
		"Platform Scorecard",
		"Oct 5", "Oct 12", "Oct 19", "Nov 30",
		"≥ 99.500%", "≤ 200 ms", "no goal",
		"99.900%",
		"250 ms",
		"$12.50",
		"partial",
		`title="3 of 7 days"`,
		"in progress",
		`hx-post="/refresh?week=2026-10-05"`,
		`name="csrf"`,
		"uptime_query",
		"Pulled",
	)
	if !strings.Contains(body, `class="cell ok"`) {
		t.Error("green cell missing for uptime 99.9 >= 99.5")
	}
	if !strings.Contains(body, `class="cell bad"`) {
		t.Error("red cell missing for latency 250 > 200")
	}
	if !strings.Contains(body, `class="cell missing"`) || !strings.Contains(body, "—") {
		t.Error("missing cells not rendered as dash")
	}
	if strings.Index(body, "Nov 30") > strings.Index(body, "Oct 5") {
		t.Error("rows are not newest first")
	}
	if got := strings.Count(body, `<span class="tag">in progress</span>`); got != 1 {
		t.Errorf("in progress tag count = %d, want 1", got)
	}
	if got := strings.Count(body, `<span class="tag">upcoming</span>`); got != 1 {
		t.Errorf("upcoming tag count = %d, want 1", got)
	}
	if !strings.Contains(rec.Header().Get("Set-Cookie"), csrfCookie+"=") {
		t.Error("index did not issue a CSRF cookie")
	}
	if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Error("security headers missing")
	}
}

func TestIndexCurrentWeekIsNeutral(t *testing.T) {
	st := &fakeStore{results: []measure.Result{
		{Key: "uptime", WeekStart: firstWeek.AddDate(0, 0, 56), Value: 10, Query: "q", PulledAt: now},
	}}
	s := newFixture(t, st, nil)
	body := get(t, s, "/").Body.String()
	if !strings.Contains(body, `class="week current"`) {
		t.Fatal("current week row not marked")
	}
	if strings.Contains(body, `class="cell bad"`) {
		t.Error("in-progress week must not show status colours")
	}
	if !strings.Contains(body, `class="cell current"`) {
		t.Error("in-progress cell not greyed")
	}
}

func TestIndexStoreErrorIs500(t *testing.T) {
	s := newFixture(t, &fakeStore{err: errors.New("db down")}, nil)
	if rec := get(t, s, "/"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func TestHealthz(t *testing.T) {
	s := newFixture(t, seed(), nil)
	if rec := get(t, s, "/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
}

func TestStaticFiles(t *testing.T) {
	s := newFixture(t, seed(), nil)
	for _, path := range []string{
		"/static/app.css",
		"/static/datum-ui/figma-tokens.css",
		"/static/datum-ui/alpha.css",
		"/static/vendor/htmx/htmx.min.js",
		"/static/theme.js",
	} {
		if rec := get(t, s, path); rec.Code != http.StatusOK {
			t.Errorf("%s = %d, want 200", path, rec.Code)
		}
	}
}

func refreshRequest(t *testing.T, s *Server, week string, csrf string, cookie bool) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"csrf": {csrf}}
	req := httptest.NewRequest(http.MethodPost, "/refresh?week="+week, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie {
		req.AddCookie(&http.Cookie{Name: csrfCookie, Value: "token-abc"})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestRefreshRerendersRow(t *testing.T) {
	rf := &fakeRefresher{}
	s := newFixture(t, seed(), rf)
	rec := refreshRequest(t, s, "2026-10-12", "token-abc", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh = %d: %s", rec.Code, rec.Body.String())
	}
	if len(rf.weeks) != 1 || !rf.weeks[0].Equal(firstWeek.AddDate(0, 0, 7)) {
		t.Fatalf("refresher called with %v", rf.weeks)
	}
	body := rec.Body.String()
	requireContains(t, body, `id="week-2026-10-12"`, "Oct 12", "99.100%", "partial")
	if strings.Contains(body, "<html") {
		t.Error("refresh must return only the row fragment")
	}
}

func TestRefreshRejectsBadCSRF(t *testing.T) {
	rf := &fakeRefresher{}
	s := newFixture(t, seed(), rf)
	if rec := refreshRequest(t, s, "2026-10-12", "wrong", true); rec.Code != http.StatusForbidden {
		t.Errorf("wrong token = %d, want 403", rec.Code)
	}
	if rec := refreshRequest(t, s, "2026-10-12", "token-abc", false); rec.Code != http.StatusForbidden {
		t.Errorf("missing cookie = %d, want 403", rec.Code)
	}
	if rec := refreshRequest(t, s, "2026-10-12", "", true); rec.Code != http.StatusForbidden {
		t.Errorf("empty token = %d, want 403", rec.Code)
	}
	if len(rf.weeks) != 0 {
		t.Fatalf("refresher ran despite CSRF failure: %v", rf.weeks)
	}
}

func TestRefreshRejectsCrossSite(t *testing.T) {
	s := newFixture(t, seed(), nil)
	form := url.Values{"csrf": {"token-abc"}}
	req := httptest.NewRequest(http.MethodPost, "/refresh?week=2026-10-12", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(&http.Cookie{Name: csrfCookie, Value: "token-abc"})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site refresh = %d, want 403", rec.Code)
	}
}

func TestRefreshRejectsUnknownWeek(t *testing.T) {
	rf := &fakeRefresher{}
	s := newFixture(t, seed(), rf)
	for _, week := range []string{"", "2026-10-06", "2025-01-06", "2027-01-04", "garbage"} {
		if rec := refreshRequest(t, s, week, "token-abc", true); rec.Code != http.StatusBadRequest {
			t.Errorf("week %q = %d, want 400", week, rec.Code)
		}
	}
	if len(rf.weeks) != 0 {
		t.Fatalf("refresher ran for unknown weeks: %v", rf.weeks)
	}
}

func TestRefreshFailureShowsRowWithError(t *testing.T) {
	rf := &fakeRefresher{err: errors.New("upstream 502")}
	s := newFixture(t, seed(), rf)
	rec := refreshRequest(t, s, "2026-10-05", "token-abc", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	requireContains(t, rec.Body.String(), "refresh failed", "250 ms")
	if strings.Contains(rec.Body.String(), "upstream 502") {
		t.Error("upstream error text leaked into the page")
	}
}

func TestRefreshRouteIsPostOnly(t *testing.T) {
	s := newFixture(t, seed(), nil)
	if rec := get(t, s, "/refresh?week=2026-10-05"); rec.Code == http.StatusOK {
		t.Fatalf("GET /refresh = %d, want non-200", rec.Code)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	base := Config{
		Store:       seed(),
		Definitions: definitions,
		Refresher:   &fakeRefresher{},
		FirstWeek:   firstWeek,
		Weeks:       3,
	}
	mutations := map[string]func(*Config){
		"no store":       func(c *Config) { c.Store = nil },
		"no refresher":   func(c *Config) { c.Refresher = nil },
		"no definitions": func(c *Config) { c.Definitions = nil },
		"no first week":  func(c *Config) { c.FirstWeek = time.Time{} },
		"no weeks":       func(c *Config) { c.Weeks = 0 },
	}
	for name, mutate := range mutations {
		c := base
		mutate(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: New succeeded, want error", name)
		}
	}
	if _, err := New(base); err != nil {
		t.Fatalf("valid config: %v", err)
	}
}

func TestFormatValue(t *testing.T) {
	cases := []struct {
		unit string
		v    float64
		want string
	}{
		{"%", 99.9, "99.900%"},
		{"ms", 249.6, "250 ms"},
		{"USD", 1234.5, "$1234.50"},
		{"", 3, "3"},
		{"reqs", 7, "7 reqs"},
	}
	for _, tc := range cases {
		if got := formatValue(tc.unit, tc.v); got != tc.want {
			t.Errorf("formatValue(%q, %v) = %q, want %q", tc.unit, tc.v, got, tc.want)
		}
	}
}
