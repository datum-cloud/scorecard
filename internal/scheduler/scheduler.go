package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/datum-cloud/scorecard/internal/measure"
	"github.com/datum-cloud/scorecard/internal/store"
)

const (
	collectTimeout = 3 * time.Minute
	fireHour       = 6
)

type Options struct {
	FirstWeek time.Time
	Weeks     int
	Now       func() time.Time
	Logger    *slog.Logger
}

type Scheduler struct {
	st   store.Store
	cs   []measure.Collector
	opts Options
}

func New(st store.Store, cs []measure.Collector, opts Options) *Scheduler {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Weeks < 0 {
		opts.Weeks = 0
	}
	return &Scheduler{st: st, cs: cs, opts: opts}
}

func (s *Scheduler) RefreshWeek(ctx context.Context, weekStart time.Time) error {
	ws := measure.WeekStart(weekStart)
	now := s.opts.Now()
	if !measure.Completed(ws, now) {
		return fmt.Errorf("week %s is not completed", ws.Format(time.DateOnly))
	}

	var errs []error
	for _, c := range s.cs {
		def := c.Definition()
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		res, err := c.Collect(cctx, ws)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("collect %s %s: %w", def.Key, ws.Format(time.DateOnly), err))
			continue
		}
		res.Key = def.Key
		res.WeekStart = ws
		if res.PulledAt.IsZero() {
			res.PulledAt = now
		}
		if err := s.st.Upsert(ctx, res); err != nil {
			errs = append(errs, fmt.Errorf("store %s %s: %w", def.Key, ws.Format(time.DateOnly), err))
		}
	}
	return errors.Join(errs...)
}

func (s *Scheduler) Backfill(ctx context.Context) error {
	now := s.opts.Now()
	weeks := s.window()
	if len(weeks) == 0 {
		return nil
	}
	last := weeks[len(weeks)-1]
	rows, err := s.st.Range(ctx, weeks[0], measure.WeekEnd(last))
	if err != nil {
		return fmt.Errorf("load existing results: %w", err)
	}
	have := make(map[string]bool, len(rows))
	for _, r := range rows {
		have[r.Key+"|"+r.WeekStart.UTC().Format(time.DateOnly)] = true
	}

	var errs []error
	for _, w := range weeks {
		if !measure.Completed(w, now) {
			continue
		}
		if !s.missingAny(w, have) {
			continue
		}
		s.opts.Logger.Info("backfilling week", "week", w.Format(time.DateOnly))
		if err := s.RefreshWeek(ctx, w); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Scheduler) Run(ctx context.Context) error {
	if err := s.Backfill(ctx); err != nil {
		s.opts.Logger.Error("backfill failed", "err", err)
	}
	for {
		now := s.opts.Now()
		timer := time.NewTimer(NextFire(now).Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		week := LastCompletedWeek(s.opts.Now())
		if err := s.RefreshWeek(ctx, week); err != nil {
			s.opts.Logger.Error("weekly refresh failed", "week", week.Format(time.DateOnly), "err", err)
		}
	}
}

func NextFire(now time.Time) time.Time {
	now = now.UTC()
	next := measure.WeekStart(now).Add(fireHour * time.Hour)
	if !next.After(now) {
		next = next.AddDate(0, 0, 7)
	}
	return next
}

func LastCompletedWeek(now time.Time) time.Time {
	return measure.WeekStart(now).AddDate(0, 0, -7)
}

func (s *Scheduler) window() []time.Time {
	if s.opts.FirstWeek.IsZero() {
		return nil
	}
	return measure.QuarterWeeks(s.opts.FirstWeek, s.opts.Weeks)
}

func (s *Scheduler) missingAny(week time.Time, have map[string]bool) bool {
	day := week.UTC().Format(time.DateOnly)
	for _, c := range s.cs {
		if !have[c.Definition().Key+"|"+day] {
			return true
		}
	}
	return false
}
