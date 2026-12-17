package clients_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	marketdata "github.com/marcuspeh/market-data-service/sdk/go"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
)

// minuteService mimics the market-data-service /market-data endpoint
// for one-minute bars.
type minuteService struct {
	requests []url.Values
	bars     []map[string]any
}

func (s *minuteService) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/market-data/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		s.requests = append(s.requests, q)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ticker": "AAPL", "from": q.Get("from"), "to": q.Get("to"),
			"interval": "1m", "backfilled_bars": 0, "bars": s.bars,
		})
	})
	return mux
}

func minuteBar(at time.Time, high, low float64) map[string]any {
	return map[string]any{
		"ticker": "AAPL", "timestamp": at.UnixMilli(),
		"open": 100.0, "high": high, "low": low, "close": 100.0,
		"volume": 1.0, "source": "cache",
	}
}

// MinuteBars asks the service for one session's one-minute bars,
// returns them oldest first, and caches them.
func TestMinuteBars_FetchesAndCachesOneSession(t *testing.T) {
	first := time.Date(2024, 1, 5, 9, 31, 0, 0, calendar.NYSE)
	second := time.Date(2024, 1, 5, 9, 32, 0, 0, calendar.NYSE)
	svc := &minuteService{
		bars: []map[string]any{
			minuteBar(second, 116, 99),
			minuteBar(first, 101, 99),
		},
	}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New())
	day := time.Date(2024, 1, 5, 0, 0, 0, 0, calendar.NYSE)

	bars, ok := m.MinuteBars("AAPL", day)
	if !ok {
		t.Fatal("MinuteBars returned no bars")
	}
	if len(bars) != 2 {
		t.Fatalf("got %d bars, want 2", len(bars))
	}
	if !bars[0].Timestamp.Equal(first) || !bars[1].Timestamp.Equal(second) {
		t.Errorf("bars not ordered oldest first: %v, %v", bars[0].Timestamp, bars[1].Timestamp)
	}

	// A second read is served from the cache.
	if _, ok := m.MinuteBars("AAPL", day); !ok {
		t.Fatal("second MinuteBars returned no bars")
	}
	if len(svc.requests) != 1 {
		t.Fatalf("service requests=%d want 1", len(svc.requests))
	}
	q := svc.requests[0]
	if got := q.Get("interval"); got != "1m" {
		t.Errorf("interval=%q want 1m", got)
	}
	if got := q.Get("from"); got != "2024-01-05" {
		t.Errorf("from=%q want 2024-01-05", got)
	}
	if got := q.Get("to"); got != "2024-01-05" {
		t.Errorf("to=%q want 2024-01-05", got)
	}
}
