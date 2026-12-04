package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/datum-cloud/scorecard/internal/measure"
)

func openTest(t *testing.T) *SQLite {
	t.Helper()
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "scorecard.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func week(day int) time.Time {
	return time.Date(2026, time.January, day, 0, 0, 0, 0, time.UTC)
}

func result(key string, ws time.Time, value float64) measure.Result {
	return measure.Result{
		Key:          key,
		WeekStart:    ws,
		Value:        value,
		Numerator:    value * 2,
		Denominator:  2,
		Partial:      true,
		Note:         "note",
		Query:        "q",
		QueryVersion: 3,
		PulledAt:     time.Date(2026, time.January, 12, 6, 30, 15, 0, time.UTC),
	}
}

func TestUpsertRoundTrip(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	want := result("stars", week(5), 42.5)

	if err := s.Upsert(ctx, want); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	got, err := s.Range(ctx, week(1), week(12))
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Range returned %d rows, want 1", len(got))
	}
	r := got[0]
	if r.Key != want.Key || r.Value != want.Value || r.Numerator != want.Numerator ||
		r.Denominator != want.Denominator || r.Partial != want.Partial ||
		r.Note != want.Note || r.Query != want.Query || r.QueryVersion != want.QueryVersion {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", r, want)
	}
	if !r.WeekStart.Equal(want.WeekStart) || !r.PulledAt.Equal(want.PulledAt) {
		t.Errorf("times: got week %v pulled %v, want week %v pulled %v",
			r.WeekStart, r.PulledAt, want.WeekStart, want.PulledAt)
	}
	if r.WeekStart.Location() != time.UTC {
		t.Errorf("week start location = %v, want UTC", r.WeekStart.Location())
	}
}

func TestUpsertOverwrites(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if err := s.Upsert(ctx, result("stars", week(5), 1)); err != nil {
		t.Fatalf("first Upsert: %v", err)
	}
	second := result("stars", week(5), 99)
	second.Partial = false
	second.Note = "re-pulled"
	if err := s.Upsert(ctx, second); err != nil {
		t.Fatalf("second Upsert: %v", err)
	}

	got, err := s.Range(ctx, week(1), week(12))
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Range returned %d rows after overwrite, want 1", len(got))
	}
	if got[0].Value != 99 || got[0].Partial || got[0].Note != "re-pulled" {
		t.Errorf("overwrite not applied: %+v", got[0])
	}
}

func TestRangeBoundsAndOrder(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	inputs := []measure.Result{
		result("b", week(12), 1),
		result("a", week(12), 1),
		result("a", week(5), 1),
		result("b", week(5), 1),
		result("a", week(19), 1),
		result("a", week(1), 1),
	}
	for _, r := range inputs {
		if err := s.Upsert(ctx, r); err != nil {
			t.Fatalf("Upsert %s %v: %v", r.Key, r.WeekStart, err)
		}
	}

	got, err := s.Range(ctx, week(5), week(19))
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	want := []struct {
		key string
		day int
	}{{"a", 5}, {"b", 5}, {"a", 12}, {"b", 12}}
	if len(got) != len(want) {
		t.Fatalf("Range returned %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Key != w.key || !got[i].WeekStart.Equal(week(w.day)) {
			t.Errorf("row %d = %s %v, want %s %v", i, got[i].Key, got[i].WeekStart, w.key, week(w.day))
		}
	}
}

func TestRangeEmpty(t *testing.T) {
	s := openTest(t)
	got, err := s.Range(context.Background(), week(1), week(31))
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Range on empty store returned %d rows", len(got))
	}
}

func TestReopenKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scorecard.db")
	ctx := context.Background()

	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	if err := s.Upsert(ctx, result("stars", week(5), 7)); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = OpenSQLite(path)
	if err != nil {
		t.Fatalf("reopen (migrations must be idempotent): %v", err)
	}
	defer s.Close()
	got, err := s.Range(ctx, week(1), week(12))
	if err != nil || len(got) != 1 || got[0].Value != 7 {
		t.Errorf("after reopen: rows=%+v err=%v", got, err)
	}
}
