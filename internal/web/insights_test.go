package web_test

import (
	"net/http"
	"testing"

	"spendbox/internal/analytics"
)

func TestInsightsAPI(t *testing.T) {
	f := newUndoFixture(t)

	// Without a period, the server selects one that has data.
	var got analytics.Insights
	f.call(http.MethodGet, "/api/insights?granularity=monthly&period=", nil, http.StatusOK, &got)
	if got.Period != "2026-11" || got.Spend.Cents != 7200 || got.UnlabeledCount != 3 {
		t.Fatalf("got period %q, spend %d, unlabeled %d; want 2026-11, 7200, 3", got.Period, got.Spend.Cents, got.UnlabeledCount)
	}
	if got.Spend.Usual != nil {
		t.Fatalf("one month is not enough to know what is usual, got %+v", got.Spend.Usual)
	}

	var yearly analytics.Insights
	f.call(http.MethodGet, "/api/insights?granularity=yearly&period=2026", nil, http.StatusOK, &yearly)
	if yearly.Period != "2026" || yearly.Spend.Cents != 7200 {
		t.Fatalf("got period %q, spend %d; want 2026, 7200", yearly.Period, yearly.Spend.Cents)
	}
}
