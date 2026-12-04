package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/datum-cloud/scorecard/internal/measure"
	"github.com/datum-cloud/scorecard/internal/store"
)

type fakeCollector struct {
	key   string
	err   error
	failN int
	mu    sync.Mutex
	got   []time.Time
	fn    func(ctx context.Context, ws time.Time)
}

func (f *fakeCollector) Definition() measure.Definition {
	return measure.Definition{Key: f.key, Name: f.key}
}

func (f *fakeCollector) Collect(ctx context.Context, ws time.Time) (measure.Result, error) {
	f.mu.Lock()
	f.got = append(f.got, ws)
	transient := len(f.got) <= f.failN
	f.mu.Unlock()
	if f.fn != nil {
		f.fn(ctx, ws)
	}
	if f.err != nil {
		return measure.Result{}, f.err
	}
	if transient {
		return measure.Result{}, errors.New("transient upstream error")
	}
	return measure.Result{Key: f.key, WeekStart: ws, Value: 1}, nil
}

func (f *fakeCollector) calls() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.got...)
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func utc(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

func openStore(t *testing.T) store.Store {
	t.Helper()
	s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "scorecard.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestNextFire(t *testing.T) {
	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"monday before fire", utc(2026, time.January, 5, 5, 59), utc(2026, time.January, 5, 6, 0)},
		{"monday exactly at fire", utc(2026, time.January, 5, 6, 0), utc(2026, time.January, 12, 6, 0)},
		{"monday after fire", utc(2026, time.January, 5, 6, 1), utc(2026, time.January, 12, 6, 0)},
		{"wednesday", utc(2026, time.January, 7, 13, 0), utc(2026, time.January, 12, 6, 0)},
		{"sunday night", utc(2026, time.January, 11, 23, 59), utc(2026, time.January, 12, 6, 0)},
		{"year boundary", utc(2025, time.December, 31, 12, 0), utc(2026, time.January, 5, 6, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NextFire(tt.now); !got.Equal(tt.want) {
				t.Errorf("NextFire(%v) = %v, want %v", tt.now, got, tt.want)
			}
		})
	}
}

func TestLastCompletedWeek(t *testing.T) {
	got := LastCompletedWeek(utc(2026, time.January, 12, 6, 0))
	if want := utc(2026, time.January, 5, 0, 0); !got.Equal(want) {
		t.Errorf("LastCompletedWeek = %v, want %v", got, want)
	}
}

func TestRefreshWeekRefusesIncompleteWeek(t *testing.T) {
	clk := &clock{now: utc(2026, time.January, 7, 12, 0)}
	c := &fakeCollector{key: "a"}
	s := New(openStore(t), []measure.Collector{c}, Options{Now: clk.Now, Logger: quietLogger()})

	err := s.RefreshWeek(context.Background(), utc(2026, time.January, 5, 0, 0))
	if err == nil || !strings.Contains(err.Error(), "not completed") {
		t.Fatalf("RefreshWeek on in-progress week: err = %v", err)
	}
	if n := len(c.calls()); n != 0 {
		t.Errorf("collector called %d times for incomplete week", n)
	}
}

func TestRefreshWeekPartialFailure(t *testing.T) {
	st := openStore(t)
	clk := &clock{now: utc(2026, time.January, 20, 0, 0)}
	ok1 := &fakeCollector{key: "ok1"}
	bad := &fakeCollector{key: "bad", err: errors.New("upstream 500")}
	ok2 := &fakeCollector{key: "ok2"}
	s := New(st, []measure.Collector{ok1, bad, ok2}, Options{Now: clk.Now, Logger: quietLogger()})

	ws := utc(2026, time.January, 12, 0, 0)
	err := s.RefreshWeek(context.Background(), ws)
	if err == nil || !strings.Contains(err.Error(), "upstream 500") {
		t.Fatalf("RefreshWeek err = %v, want joined failure for bad", err)
	}
	if len(ok2.calls()) != 1 {
		t.Errorf("collector after failure was not run")
	}

	rows, err := st.Range(context.Background(), ws, measure.WeekEnd(ws))
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	keys := map[string]bool{}
	for _, r := range rows {
		keys[r.Key] = true
	}
	if !keys["ok1"] || !keys["ok2"] || keys["bad"] {
		t.Errorf("stored keys = %v, want ok1 and ok2 only", keys)
	}
}

func TestBackfillFillsOnlyMissingCompletedWeeks(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	clk := &clock{now: utc(2026, time.January, 22, 0, 0)}
	a := &fakeCollector{key: "a"}
	b := &fakeCollector{key: "b"}
	first := utc(2025, time.December, 29, 0, 0)
	s := New(st, []measure.Collector{a, b}, Options{
		FirstWeek: first, Weeks: 5, Now: clk.Now, Logger: quietLogger(),
	})

	for _, ws := range []time.Time{first, first.AddDate(0, 0, 7)} {
		for _, k := range []string{"a", "b"} {
			if err := st.Upsert(ctx, measure.Result{Key: k, WeekStart: ws}); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
	}

	if err := s.Backfill(ctx); err != nil {
		t.Fatalf("Backfill: %v", err)
	}

	completedMissing := []time.Time{first.AddDate(0, 0, 14)}
	for name, c := range map[string]*fakeCollector{"a": a, "b": b} {
		got := c.calls()
		if len(got) != len(completedMissing) {
			t.Fatalf("collector %s calls = %v, want %v", name, got, completedMissing)
		}
		for i, w := range completedMissing {
			if !got[i].Equal(w) {
				t.Errorf("collector %s call %d = %v, want %v", name, i, got[i], w)
			}
		}
	}
}

func TestBackfillSkipsIncompleteWeeks(t *testing.T) {
	clk := &clock{now: utc(2026, time.January, 8, 0, 0)}
	c := &fakeCollector{key: "a"}
	first := utc(2025, time.December, 29, 0, 0)
	s := New(openStore(t), []measure.Collector{c}, Options{
		FirstWeek: first, Weeks: 3, Now: clk.Now, Logger: quietLogger(),
	})
	if err := s.Backfill(context.Background()); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	got := c.calls()
	if len(got) != 1 || !got[0].Equal(first) {
		t.Errorf("calls = %v, want only the completed week %v", got, first)
	}
}

func TestBackfillCollectsOnlyMissingPairs(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	clk := &clock{now: utc(2026, time.January, 22, 0, 0)}
	a := &fakeCollector{key: "a"}
	b := &fakeCollector{key: "b"}
	first := utc(2025, time.December, 29, 0, 0)
	second := first.AddDate(0, 0, 7)
	s := New(st, []measure.Collector{a, b}, Options{
		FirstWeek: first, Weeks: 2, Now: clk.Now, Logger: quietLogger(),
	})
	if err := st.Upsert(ctx, measure.Result{Key: "a", WeekStart: first}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := st.Upsert(ctx, measure.Result{Key: "a", WeekStart: second}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := st.Upsert(ctx, measure.Result{Key: "b", WeekStart: second}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := s.Backfill(ctx); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if got := a.calls(); len(got) != 0 {
		t.Errorf("collector a calls = %v, want none", got)
	}
	if got := b.calls(); len(got) != 1 || !got[0].Equal(first) {
		t.Errorf("collector b calls = %v, want only %v", got, first)
	}
}

func TestRunBackfillsThenFiresOnMonday(t *testing.T) {
	st := openStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := &clock{now: time.Date(2026, time.January, 12, 5, 59, 59, 0, time.UTC)}
	lastWeek := utc(2026, time.January, 5, 0, 0)
	recent := []time.Time{lastWeek, lastWeek.AddDate(0, 0, -7), lastWeek.AddDate(0, 0, -14)}
	c := &fakeCollector{key: "a", fn: func(_ context.Context, ws time.Time) {
		if ws.Equal(recent[len(recent)-1]) {
			cancel()
		}
	}}
	s := New(st, []measure.Collector{c}, Options{
		FirstWeek: lastWeek, Weeks: 1, Now: clk.Now, Logger: quietLogger(),
	})
	if err := st.Upsert(ctx, measure.Result{Key: "a", WeekStart: lastWeek}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not fire the Monday refresh and return")
	}
	got := c.calls()
	if len(got) != len(recent) {
		t.Fatalf("collector calls = %v, want %v", got, recent)
	}
	for i, w := range recent {
		if !got[i].Equal(w) {
			t.Errorf("collector call %d = %v, want %v", i, got[i], w)
		}
	}
}

func TestRunRetriesMissingPairsHourly(t *testing.T) {
	st := openStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := &clock{now: utc(2026, time.January, 12, 12, 0)}
	week := utc(2026, time.January, 5, 0, 0)
	a := &fakeCollector{key: "a"}
	b := &fakeCollector{key: "b", failN: 1}
	s := New(st, []measure.Collector{a, b}, Options{
		FirstWeek: week, Weeks: 1, BackfillEvery: 5 * time.Millisecond,
		Now: clk.Now, Logger: quietLogger(),
	})
	if err := st.Upsert(ctx, measure.Result{Key: "a", WeekStart: week}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, err := st.Range(ctx, week, measure.WeekEnd(week))
		if err != nil {
			t.Fatalf("Range: %v", err)
		}
		if len(rows) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hourly backfill did not store the missing pair")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := a.calls(); len(got) != 0 {
		t.Errorf("collector a calls = %v, want none", got)
	}
	if got := b.calls(); len(got) != 2 || !got[0].Equal(week) || !got[1].Equal(week) {
		t.Errorf("collector b calls = %v, want the failed week retried once", got)
	}
}

func TestRunReturnsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	clk := &clock{now: utc(2026, time.January, 7, 0, 0)}
	s := New(openStore(t), nil, Options{Now: clk.Now, Logger: quietLogger()})

	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
