package collect

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/datum-cloud/scorecard/internal/mcp"
	"github.com/datum-cloud/scorecard/internal/measure"
)

func TestDefinitionsCoverFiveMeasurables(t *testing.T) {
	defs := Definitions()
	want := []string{"edge_platform_success", "api_availability", "signin_success", "edge_p95_ms", "cost_per_million_requests"}
	if len(defs) != len(want) {
		t.Fatalf("Definitions() has %d entries, want %d", len(defs), len(want))
	}
	for i, def := range defs {
		if def.Key != want[i] {
			t.Errorf("Definitions()[%d].Key = %q, want %q", i, def.Key, want[i])
		}
	}
	collectors := All(mcp.New("http://unused", "k", nil), Config{})
	if len(collectors) != len(want) {
		t.Fatalf("All() has %d collectors, want %d", len(collectors), len(want))
	}
	for i, c := range collectors {
		if c.Definition() != defs[i] {
			t.Errorf("collector %d definition = %+v, want %+v", i, c.Definition(), defs[i])
		}
	}
}

func TestGoalsAndDirections(t *testing.T) {
	byKey := map[string]measure.Definition{}
	for _, def := range Definitions() {
		byKey[def.Key] = def
	}
	if d := byKey["edge_platform_success"]; !d.HasGoal || d.Goal != 99.9 || d.Direction != measure.HigherIsBetter {
		t.Errorf("edge_platform_success = %+v", d)
	}
	if d := byKey["signin_success"]; !d.HasGoal || d.Goal != 99.5 {
		t.Errorf("signin_success = %+v", d)
	}
	for _, key := range []string{"edge_p95_ms", "cost_per_million_requests"} {
		if d := byKey[key]; d.HasGoal || d.Direction != measure.LowerIsBetter {
			t.Errorf("%s = %+v, want no goal and lower-is-better", key, d)
		}
	}
}

func TestPercentResultMatchesObservedWeeks(t *testing.T) {
	week := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		bad   float64
		total float64
		want  float64
	}{
		{name: "api 2026-11-16", bad: 1303, total: 150139176, want: 99.999132},
		{name: "api 2026-11-23", bad: 5027, total: 159708391, want: 99.996853},
		{name: "signin 2026-11-23", bad: 79, total: 404839, want: 99.980483},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := percentResult(apiAvailabilityDef, week, tc.total-tc.bad, tc.total, "q", time.Now())
			if err != nil {
				t.Fatalf("percentResult: %v", err)
			}
			if math.Abs(r.Value-tc.want) > 1e-5 {
				t.Fatalf("Value = %.6f, want %.6f", r.Value, tc.want)
			}
			if r.Numerator != tc.total-tc.bad || r.Denominator != tc.total {
				t.Fatalf("Numerator/Denominator = %v/%v", r.Numerator, r.Denominator)
			}
			if r.QueryVersion != 1 {
				t.Fatalf("QueryVersion = %d, want 1", r.QueryVersion)
			}
		})
	}
}

func TestPercentResultRejectsNoTraffic(t *testing.T) {
	if _, err := percentResult(apiAvailabilityDef, time.Now(), 0, 0, "q", time.Now()); err == nil {
		t.Fatal("percentResult accepted zero traffic")
	}
}

func TestEdgePlatformSuccessValue(t *testing.T) {
	requests, platform := 1840498.0, 889.0
	r, err := percentResult(edgePlatformSuccessDef, time.Now(), requests-platform, requests, "q", time.Now())
	if err != nil {
		t.Fatalf("percentResult: %v", err)
	}
	want := 100 * (1 - platform/requests)
	if math.Abs(r.Value-want) > 1e-9 {
		t.Fatalf("Value = %.9f, want %.9f", r.Value, want)
	}
	if ok, known := r.OnTrack(edgePlatformSuccessDef); !known || !ok {
		t.Fatalf("OnTrack = %v, %v; want on track against 99.9", ok, known)
	}
}

func TestBillingCostSQLInlinesWindow(t *testing.T) {
	start := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	sql := billingCostSQL("proj.ds.tbl", start, measure.WeekEnd(start))
	for _, want := range []string{
		"FROM `proj.ds.tbl`",
		"usage_start_time >= TIMESTAMP('2026-11-23T00:00:00Z')",
		"usage_start_time < TIMESTAMP('2026-11-30T00:00:00Z')",
		"UNNEST(credits)",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("SQL missing %q:\n%s", want, sql)
		}
	}
}

func TestCostCollectorRejectsUnsafeTableName(t *testing.T) {
	c := costPerMillion{metrics: mcp.New("http://unused", "k", nil), cfg: Config{
		Grafana:              mcp.New("http://unused", "k", nil),
		BillingTable:         "p.d.t; DROP TABLE x",
		BillingDatasourceUID: "uid",
	}}
	if _, err := c.Collect(context.Background(), time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("Collect accepted a table name with SQL metacharacters")
	}
}

func TestWeekWindowRequiresMonday(t *testing.T) {
	if _, _, err := weekWindow(time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("weekWindow accepted a Tuesday")
	}
	start, end, err := weekWindow(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC))
	if err != nil || end.Sub(start) != 7*24*time.Hour {
		t.Fatalf("weekWindow = %v, %v, %v", start, end, err)
	}
}
