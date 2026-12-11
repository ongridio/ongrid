package logquery

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestQueryRangeWithFractionalStep(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step, err := strconv.ParseFloat(r.URL.Query().Get("step"), 64)
		if err != nil || step != 1.5 {
			http.Error(w, fmt.Sprintf("expected a numeric step of 1.5 seconds, got %q", r.URL.Query().Get("step")), http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
	}))
	t.Cleanup(server.Close)

	client := NewWithHTTPClient(server.URL, server.Client(), nil)
	start := time.Date(2026, 8, 18, 10, 0, 0, 0, time.UTC)
	result, err := client.QueryRange(t.Context(), QueryRangeOptions{
		Query: `count_over_time({service_name="example"}[1m])`,
		Start: start,
		End:   start.Add(time.Minute),
		Step:  1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("QueryRange() error = %v", err)
	}
	if result.ResultType != "matrix" {
		t.Fatalf("QueryRange() result type = %q, want matrix", result.ResultType)
	}
}
