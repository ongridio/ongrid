package logs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/logquery"
)

type idleStructuredSearcher struct{}

func (idleStructuredSearcher) Search(context.Context, logquery.SearchRequest) (*logquery.SearchResult, error) {
	return &logquery.SearchResult{}, nil
}

func (idleStructuredSearcher) Count(context.Context, logquery.SearchRequest) (uint64, error) {
	return 0, nil
}

func (idleStructuredSearcher) Fields(context.Context, time.Time, time.Time, logquery.Scope) ([]logquery.Field, error) {
	return nil, nil
}

func (idleStructuredSearcher) FieldValues(context.Context, logquery.FieldValuesRequest) ([]string, error) {
	return nil, nil
}

func (idleStructuredSearcher) Histogram(context.Context, logquery.SearchRequest, time.Duration) ([]logquery.HistogramBucket, error) {
	return nil, nil
}

type cursorRecordingSearcher struct {
	idleStructuredSearcher
	closed []string
}

func (s *cursorRecordingSearcher) CloseCursor(_ context.Context, cursor string) error {
	s.closed = append(s.closed, cursor)
	return nil
}

func TestSearchLogsInvalidObservedTimestampPreservesJSONResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_pit"):
			io.WriteString(w, `{"id":"pit"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/_search":
			io.WriteString(w, `{"hits":{"hits":[
				{"_id":"bad-required","_source":{"@timestamp":"253402300800000"}},
				{"_id":"good","_source":{"@timestamp":"1795660618725.408000","observed_timestamp":"253402300800000","body":{"text":"keep me"}}}
			]}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/_pit":
			io.WriteString(w, `{"succeeded":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := logquery.NewElasticsearchClient(logquery.ElasticsearchConfig{
		Endpoint: server.URL, APIKey: "test-key", AllowInsecureHTTP: true,
	}, server.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/logs/search", strings.NewReader(
		`{"start":"2026-11-26T02:00:00Z","end":"2026-11-26T03:00:00Z"}`))
	rec := httptest.NewRecorder()
	backendTestRouter(NewHandlerWithSearcher(nil, client)).ServeHTTP(rec, req)
	var response struct {
		Data logquery.SearchResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q error=%v", rec.Code, rec.Body.String(), err)
	}
	records := response.Data.Records
	if len(records) != 1 || records[0].ID != "good" || records[0].Message != "keep me" || !records[0].ObservedTimestamp.IsZero() {
		t.Fatalf("records = %#v", records)
	}
}

func TestCloseSearchCursorReleasesBackendState(t *testing.T) {
	searcher := &cursorRecordingSearcher{}
	req := httptest.NewRequest(http.MethodPost, "/v1/logs/cursor/close", strings.NewReader(`{"cursor":"opaque-pit"}`))
	rec := httptest.NewRecorder()
	backendTestRouter(NewHandlerWithSearcher(nil, searcher)).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(searcher.closed) != 1 || searcher.closed[0] != "opaque-pit" {
		t.Fatalf("closed cursors = %#v", searcher.closed)
	}
}

func TestCloseSearchCursorRejectsEmptyCursor(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/logs/cursor/close", strings.NewReader(`{"cursor":""}`))
	rec := httptest.NewRecorder()
	backendTestRouter(NewHandlerWithSearcher(nil, &cursorRecordingSearcher{})).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExpensiveStructuredLogEndpointsShareConcurrencyLimit(t *testing.T) {
	handler := NewHandlerWithSearcher(nil, idleStructuredSearcher{})
	handler.searchWait = 5 * time.Millisecond
	for range maxConcurrentStructuredSearches {
		if !handler.acquireSearchSlot(context.Background()) {
			t.Fatal("failed to reserve search slot")
		}
	}
	t.Cleanup(func() {
		for range maxConcurrentStructuredSearches {
			handler.releaseSearchSlot()
		}
	})

	end := time.Now().UTC()
	search := `{"start":"` + end.Add(-time.Hour).Format(time.RFC3339Nano) + `","end":"` + end.Format(time.RFC3339Nano) + `"}`
	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "search", method: http.MethodPost, path: "/v1/logs/search", body: search},
		{name: "field values", method: http.MethodPost, path: "/v1/logs/field-values", body: `{}`},
		{name: "histogram", method: http.MethodPost, path: "/v1/logs/histogram", body: `{"search":` + search + `,"interval":"1m"}`},
		{name: "context", method: http.MethodPost, path: "/v1/logs/context", body: `{"timestamp":"` + end.Format(time.RFC3339Nano) + `"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			rec := httptest.NewRecorder()
			backendTestRouter(handler).ServeHTTP(rec, req)

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), "LOG_QUERY_BUSY") {
				t.Fatalf("headers=%v body=%s", rec.Header(), rec.Body.String())
			}
		})
	}
}

func TestFieldsDoesNotConsumeStructuredSearchSlot(t *testing.T) {
	handler := NewHandlerWithSearcher(nil, idleStructuredSearcher{})
	for range maxConcurrentStructuredSearches {
		if !handler.acquireSearchSlot(context.Background()) {
			t.Fatal("failed to reserve search slot")
		}
	}
	t.Cleanup(func() {
		for range maxConcurrentStructuredSearches {
			handler.releaseSearchSlot()
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/logs/fields", nil)
	rec := httptest.NewRecorder()
	backendTestRouter(handler).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSearchWaitsForAvailableSlot(t *testing.T) {
	handler := NewHandlerWithSearcher(nil, idleStructuredSearcher{})
	handler.searchSlots = make(chan struct{}, 1)
	handler.searchWait = 100 * time.Millisecond
	if !handler.acquireSearchSlot(context.Background()) {
		t.Fatal("failed to reserve search slot")
	}
	timer := time.AfterFunc(10*time.Millisecond, handler.releaseSearchSlot)
	t.Cleanup(func() { timer.Stop() })

	end := time.Now().UTC()
	body := `{"start":"` + end.Add(-time.Hour).Format(time.RFC3339Nano) + `","end":"` + end.Format(time.RFC3339Nano) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/logs/search", strings.NewReader(body))
	rec := httptest.NewRecorder()
	backendTestRouter(handler).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}
