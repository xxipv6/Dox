package desktop

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/xxipv6/Dox/internal/store"
)

func TestParseKimiMonthlyUsages(t *testing.T) {
	raw := `{
  "usage": {"limit": "100", "remaining": "100", "resetTime": "2027-01-05T05:57:29Z"},
  "limits": [{
    "detail": {"limit": "100", "remaining": "90", "used": "10", "resetTime": "2026-12-30T12:57:29Z"},
    "window": {"duration": 300, "timeUnit": "TIME_UNIT_MINUTE"}
  }],
  "usages": {
    "limit_5h": {"reset_time": "2026-12-30T12:57:28Z", "used_ratio": 0.0967},
    "limit_month_code": {"reset_time": "2027-01-07T05:57:29Z", "used_ratio": 0.7543},
    "limit_month_total": {"reset_time": "2027-01-07T05:57:29Z", "used_ratio": 0.9103}
  }
}`
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	out := parseKimi(store.AIAccountSummary{ID: "1", Name: "k", Provider: "kimi"}, data)
	if !out.OK {
		t.Fatal("expected ok")
	}
	if out.WeeklyUsed != nil || out.WeeklyReset != "" {
		t.Fatalf("expected no weekly quota, got %+v", out)
	}
	if out.MonthlyUsed == nil || math.Abs(*out.MonthlyUsed-75.43) > 1e-6 {
		t.Fatalf("MonthlyUsed = %v", out.MonthlyUsed)
	}
	if out.MonthlyRemaining == nil || math.Abs(*out.MonthlyRemaining-24.57) > 1e-6 {
		t.Fatalf("MonthlyRemaining = %v", out.MonthlyRemaining)
	}
	if out.MonthlyReset != "2027-01-07T05:57:29Z" {
		t.Fatalf("MonthlyReset = %q", out.MonthlyReset)
	}
	if out.FiveHourUsed == nil || math.Abs(*out.FiveHourUsed-9.67) > 1e-6 {
		t.Fatalf("FiveHourUsed = %v", out.FiveHourUsed)
	}
	if out.FiveHourReset != "2026-12-30T12:57:28Z" {
		t.Fatalf("FiveHourReset = %q", out.FiveHourReset)
	}
}

func TestParseKimiNeverReturnsWeekly(t *testing.T) {
	var data map[string]any
	_ = json.Unmarshal([]byte(`{
  "usage": {"limit": "100", "used": "25", "remaining": "75", "resetTime": "2027-01-05T00:00:00Z"},
  "limits": [{"detail": {"used": "10", "limit": "100"}, "window": {"duration": 300, "timeUnit": "TIME_UNIT_MINUTE"}}]
}`), &data)
	out := parseKimi(store.AIAccountSummary{}, data)
	if out.WeeklyUsed != nil || out.WeeklyReset != "" {
		t.Fatalf("expected no weekly quota even without usages, got %+v", out)
	}
	if out.FiveHourUsed == nil || *out.FiveHourUsed != 10 {
		t.Fatalf("FiveHourUsed = %v", out.FiveHourUsed)
	}
}
