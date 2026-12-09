package web

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/datum-cloud/scorecard/internal/measure"
)

const missingValue = "—"

type pageData struct {
	User    string
	Columns []column
	Rows    []row
}

type column struct {
	Key  string
	Name string
	Goal string
}

type row struct {
	Week    string
	ISO     string
	Current bool
	Tag     string
	CSRF    string
	Cells   []cell
	Error   string
}

type cell struct {
	Class       string
	Value       string
	Partial     bool
	Note        string
	Title       string
	HasDetail   bool
	Numerator   string
	Denominator string
	Query       string
	PulledAt    string
}

type resultKey struct {
	key  string
	week time.Time
}

func (s *Server) columns() []column {
	cols := make([]column, len(s.cfg.Definitions))
	for i, d := range s.cfg.Definitions {
		cols[i] = column{Key: d.Key, Name: d.Name, Goal: goalLabel(d)}
	}
	return cols
}

// loadRows builds one row per week, newest first. Weeks with no stored result
// render as missing cells.
func (s *Server) loadRows(ctx context.Context, weeks []time.Time, csrf string) ([]row, error) {
	if len(weeks) == 0 {
		return nil, nil
	}
	from := weeks[0]
	to := measure.WeekEnd(weeks[len(weeks)-1])
	results, err := s.cfg.Store.Range(ctx, from, to)
	if err != nil {
		return nil, err
	}

	latest := make(map[resultKey]measure.Result, len(results))
	for _, r := range results {
		k := resultKey{key: r.Key, week: measure.WeekStart(r.WeekStart)}
		if prev, ok := latest[k]; !ok || r.PulledAt.After(prev.PulledAt) {
			latest[k] = r
		}
	}

	now := s.cfg.Now()
	rows := make([]row, 0, len(weeks))
	for i := len(weeks) - 1; i >= 0; i-- {
		week := weeks[i]
		current := !measure.Completed(week, now)
		wr := row{
			Week:    week.Format("Jan 2"),
			ISO:     week.Format(weekLayout),
			Current: current,
			CSRF:    csrf,
		}
		if current {
			wr.Tag = "upcoming"
			if !week.After(now) {
				wr.Tag = "in progress"
			}
		}
		for _, d := range s.cfg.Definitions {
			r, ok := latest[resultKey{key: d.Key, week: week}]
			wr.Cells = append(wr.Cells, buildCell(d, r, ok, current))
		}
		rows = append(rows, wr)
	}
	return rows, nil
}

func buildCell(d measure.Definition, r measure.Result, found, current bool) cell {
	if !found {
		return cell{Class: "missing", Value: missingValue}
	}
	c := cell{
		Class:       "neutral",
		Value:       formatValue(d.Unit, r.Value),
		Partial:     r.Partial,
		Note:        r.Note,
		HasDetail:   true,
		Numerator:   strconv.FormatFloat(r.Numerator, 'f', -1, 64),
		Denominator: strconv.FormatFloat(r.Denominator, 'f', -1, 64),
		Query:       r.Query,
		PulledAt:    r.PulledAt.UTC().Format("2006-01-02 15:04 MST"),
	}
	if r.Partial && r.Note != "" {
		c.Title = r.Note
	} else {
		c.Title = fmt.Sprintf("%s / %s", c.Numerator, c.Denominator)
	}
	switch ok, known := r.OnTrack(d); {
	case current:
		c.Class = "current"
	case known && ok:
		c.Class = "ok"
	case known:
		c.Class = "bad"
	}
	return c
}

func formatValue(unit string, v float64) string {
	switch unit {
	case "%":
		return fmt.Sprintf("%.3f%%", v)
	case "ms":
		return fmt.Sprintf("%.0f ms", v)
	case "USD":
		return fmt.Sprintf("$%.2f", v)
	case "":
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return strconv.FormatFloat(v, 'f', -1, 64) + " " + unit
	}
}

func goalLabel(d measure.Definition) string {
	if !d.HasGoal {
		return "no goal"
	}
	if d.Direction == measure.LowerIsBetter {
		return "≤ " + formatValue(d.Unit, d.Goal)
	}
	return "≥ " + formatValue(d.Unit, d.Goal)
}
