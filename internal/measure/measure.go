package measure

import (
	"context"
	"time"
)

type Direction int

const (
	HigherIsBetter Direction = iota
	LowerIsBetter
)

type Definition struct {
	Key       string
	Name      string
	Unit      string
	Goal      float64
	HasGoal   bool
	Direction Direction
}

type Result struct {
	Key          string
	WeekStart    time.Time
	Value        float64
	Numerator    float64
	Denominator  float64
	Partial      bool
	Note         string
	Query        string
	QueryVersion int
	PulledAt     time.Time
}

func (r Result) OnTrack(d Definition) (ok bool, known bool) {
	if !d.HasGoal {
		return false, false
	}
	if d.Direction == LowerIsBetter {
		return r.Value <= d.Goal, true
	}
	return r.Value >= d.Goal, true
}

type Collector interface {
	Definition() Definition
	Collect(ctx context.Context, weekStart time.Time) (Result, error)
}

func WeekStart(t time.Time) time.Time {
	t = t.UTC()
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7
	}
	d := t.AddDate(0, 0, -(wd - 1))
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
}

func WeekEnd(weekStart time.Time) time.Time {
	return weekStart.AddDate(0, 0, 7)
}

func Completed(weekStart, now time.Time) bool {
	return !now.Before(WeekEnd(weekStart))
}

func QuarterWeeks(first time.Time, n int) []time.Time {
	weeks := make([]time.Time, n)
	for i := range weeks {
		weeks[i] = WeekStart(first).AddDate(0, 0, 7*i)
	}
	return weeks
}
