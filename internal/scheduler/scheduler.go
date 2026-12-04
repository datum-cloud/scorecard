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
	backfillEvery  = time.Hour
	recentWeeks    = 3
)

type Options struct {
	FirstWeek     time.Time
	Weeks         int
	BackfillEvery time.Duration
	Now           func() time.Time
	Logger        *slog.Logger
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
	if opts.BackfillEvery <= 0 {
		opts.BackfillEvery = backfillEvery
	}
	if opts.Weeks < 0 {
		opts.Weeks = 0
	}
	return &Scheduler{st: st, cs: cs, opts: opts}
}

func (s *Scheduler) RefreshWeek(ctx context.Context, weekStart time.Time) error {
	ws := measure.WeekStart(weekStart)
	if !measure.Completed(ws, s.opts.Now()) {
		return fmt.Errorf("week %s is not completed", ws.Format(time.DateOnly))
	}
	return s.collect(ctx, ws, s.cs)
}

func (s *Scheduler) collect(ctx context.Context, ws time.Time, cs []measure.Collector) error {
	now := s.opts.Now()
	var errs []error
	for _, c := range cs {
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

// Backfill collects only the (collector, week) pairs in completed weeks of the
// window that have no stored result.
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
		missing := s.missing(w, have)
		if len(missing) == 0 {
			continue
		}
		s.opts.Logger.Info("backfilling week", "week", w.Format(time.DateOnly), "collectors", len(missing))
		if err := s.collect(ctx, w, missing); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// refreshRecent re-collects the last recentWeeks completed weeks for every
// collector, because the billing export lands days after a week closes.
func (s *Scheduler) refreshRecent(ctx context.Context) error {
	var errs []error
	last := LastCompletedWeek(s.opts.Now())
	for i := 0; i < recentWeeks && ctx.Err() == nil; i++ {
		if err := s.collect(ctx, last.AddDate(0, 0, -7*i), s.cs); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Scheduler) Run(ctx context.Context) error {
	s.logFailure("backfill failed", s.Backfill(ctx))

	ticker := time.NewTicker(s.opts.BackfillEvery)
	defer ticker.Stop()
	timer := time.NewTimer(s.untilFire())
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.logFailure("backfill failed", s.Backfill(ctx))
		case <-timer.C:
			s.logFailure("weekly refresh failed", s.refreshRecent(ctx))
			timer.Reset(s.untilFire())
		}
	}
}

func (s *Scheduler) untilFire() time.Duration {
	now := s.opts.Now()
	return NextFire(now).Sub(now)
}

func (s *Scheduler) logFailure(msg string, err error) {
	if err != nil {
		s.opts.Logger.Error(msg, "err", err)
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

func (s *Scheduler) missing(week time.Time, have map[string]bool) []measure.Collector {
	day := week.UTC().Format(time.DateOnly)
	var out []measure.Collector
	for _, c := range s.cs {
		if !have[c.Definition().Key+"|"+day] {
			out = append(out, c)
		}
	}
	return out
}
