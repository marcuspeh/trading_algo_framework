package clients_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	marketdata "github.com/marcuspeh/market-data-service/sdk/go"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
)

// batchService mimics the market-data-service /market-data/batch
// endpoint: it answers a set of symbols in one request, and a symbol it
// cannot serve comes back in errors rather than failing the batch.
type batchService struct {
	dates   []time.Time
	failing map[string]bool

	mu      sync.Mutex
	batches [][]string
}

func (s *batchService) nyMidnight(d time.Time) int64 {
	ny, _ := time.LoadLocation("America/New_York")
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, ny).UnixMilli()
}

func (s *batchService) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/market-data/batch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Symbols []string `json:"symbols"`
			From    string   `json:"from"`
			To      string   `json:"to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		s.batches = append(s.batches, body.Symbols)
		s.mu.Unlock()

		from, _ := time.Parse("2006-01-02", body.From)
		to, _ := time.Parse("2006-01-02", body.To)

		results := []map[string]any{}
		errors := []map[string]any{}
		for _, ticker := range body.Symbols {
			if s.failing[ticker] {
				errors = append(errors, map[string]any{
					"ticker": ticker, "status_code": 502, "detail": "upstream error",
				})
				continue
			}
			bars := []map[string]any{}
			for _, d := range s.dates {
				if !d.Before(from) && !d.After(to) {
					bars = append(bars, map[string]any{
						"ticker": ticker, "timestamp": s.nyMidnight(d),
						"open": 100.0, "high": 101.0, "low": 99.0, "close": 100.0,
						"volume": 1.0, "source": "cache",
					})
				}
			}
			results = append(results, map[string]any{
				"ticker": ticker, "from": body.From, "to": body.To,
				"backfilled_bars": 0, "bars": bars,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": results, "errors": errors,
		})
	})
	return mux
}

func (s *batchService) requested() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.batches))
	copy(out, s.batches)
	return out
}

// A whole universe is asked for in one request, and every symbol comes
// back with its own bars.
func TestMarket_BarsBatchServesEverySymbolInOneRequest(t *testing.T) {
	dates := sessions(2024, time.January, 10)
	svc := &batchService{dates: dates}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New())

	got, err := m.BarsBatch(context.Background(), []string{"AAPL", "MSFT"}, 3, dates[9])
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d symbols, want 2", len(got))
	}
	for _, symbol := range []string{"AAPL", "MSFT"} {
		if len(got[symbol]) != 3 {
			t.Errorf("%s: got %d bars, want 3", symbol, len(got[symbol]))
		}
	}
	if batches := svc.requested(); len(batches) != 1 {
		t.Fatalf("the service was asked %d times, want 1", len(batches))
	}
}

// A symbol the service cannot serve is left out rather than failing the
// whole batch: one name without history does not stop the others.
func TestMarket_BarsBatchLeavesOutASymbolTheServiceCannotServe(t *testing.T) {
	dates := sessions(2024, time.January, 10)
	svc := &batchService{dates: dates, failing: map[string]bool{"MSFT": true}}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New())

	got, err := m.BarsBatch(context.Background(), []string{"AAPL", "MSFT"}, 3, dates[9])
	if err != nil {
		t.Fatalf("the batch failed for one bad symbol: %v", err)
	}
	if _, ok := got["MSFT"]; ok {
		t.Error("MSFT should not be in the map")
	}
	if _, ok := got["AAPL"]; !ok {
		t.Error("AAPL should be in the map")
	}
}

// The bars of a batch keep the symbol they belong to, so a strategy
// reading the map cannot mix two names up.
func TestMarket_BarsBatchKeepsTheSymbolOnEachBar(t *testing.T) {
	dates := sessions(2024, time.January, 10)
	svc := &batchService{dates: dates}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New())

	got, err := m.BarsBatch(context.Background(), []string{"AAPL", "MSFT"}, 2, dates[9])
	if err != nil {
		t.Fatal(err)
	}
	for symbol, bars := range got {
		for _, b := range bars {
			if b.Symbol != symbol {
				t.Errorf("bar of %s is stamped %s", symbol, b.Symbol)
			}
		}
	}
}

// captureLogger keeps the lines the adapter logged.
type captureLogger struct {
	mu    sync.Mutex
	lines []string
}

func (c *captureLogger) Info(msg string, fields ...any)  { c.add(msg, fields) }
func (c *captureLogger) Warn(msg string, fields ...any)  { c.add(msg, fields) }
func (c *captureLogger) Error(msg string, fields ...any) { c.add(msg, fields) }

func (c *captureLogger) add(msg string, fields []any) {
	line := msg
	for i := 0; i+1 < len(fields); i += 2 {
		line += fmt.Sprintf(" %v=%v", fields[i], fields[i+1])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

func (c *captureLogger) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.lines))
	copy(out, c.lines)
	return out
}

// A symbol the service reported an error for is left out of the map,
// and the adapter says so: a caller cannot tell a symbol with no
// history from one the service could not answer for.
func TestMarket_BarsBatchLogsASymbolTheServiceCouldNotServe(t *testing.T) {
	dates := sessions(2024, time.January, 10)
	svc := &batchService{dates: dates, failing: map[string]bool{"MSFT": true}}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	log := &captureLogger{}
	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New()).WithLogger(log)

	if _, err := m.BarsBatch(context.Background(), []string{"AAPL", "MSFT"}, 3, dates[9]); err != nil {
		t.Fatal(err)
	}

	found := false
	for _, line := range log.all() {
		if strings.Contains(line, "MSFT") && strings.Contains(line, "502") {
			found = true
		}
	}
	if !found {
		t.Errorf("the symbol the service could not serve was not logged: %v", log.all())
	}
}

// A horizon asks for a symbol's whole history in one request, and a
// series the service answered only part of is asked for again: the
// sessions it did not return are still outstanding.
//
// The cache records what the service actually returned, not what was
// asked for, and the horizon must not short-circuit that.
func TestMarket_HorizonAsksForAMissingSessionAgain(t *testing.T) {
	dates := sessions(2024, time.January, 10)
	svc := &batchService{dates: dates}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	// The backtest runs to the end of January; the service holds bars
	// only through the last of the dates.
	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New()).
		WithHorizon(time.Date(2024, 1, 31, 0, 0, 0, 0, time.UTC))

	if _, err := m.BarsBatch(context.Background(), []string{"AAPL"}, 1, dates[9]); err != nil {
		t.Fatal(err)
	}
	before := len(svc.requested())

	if _, err := m.BarsBatch(context.Background(), []string{"AAPL"}, 1, dates[9]); err != nil {
		t.Fatal(err)
	}
	if got := len(svc.requested()); got <= before {
		t.Errorf("the sessions the service did not return were not asked for again: %d requests, want more than %d",
			got, before)
	}
}

// A horizon still makes one request per symbol: a series the service
// answered in full is served from the cache after that.
func TestMarket_HorizonServesAWholeSeriesFromTheCache(t *testing.T) {
	dates := sessions(2024, time.January, 10)
	svc := &batchService{dates: dates}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New()).WithHorizon(dates[9])

	for i := 0; i < 2; i++ {
		got, err := m.BarsBatch(context.Background(), []string{"AAPL"}, 3, dates[9])
		if err != nil {
			t.Fatal(err)
		}
		if len(got["AAPL"]) != 3 {
			t.Fatalf("call %d: got %d bars, want 3", i+1, len(got["AAPL"]))
		}
	}
	if batches := svc.requested(); len(batches) != 1 {
		t.Fatalf("the service was asked %d times, want 1", len(batches))
	}
}

// tradingDays returns the given number of trading days from the date.
func tradingDays(from time.Time, count int) []time.Time {
	out := make([]time.Time, 0, count)
	for d := from; len(out) < count; d = d.AddDate(0, 0, 1) {
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			continue
		}
		out = append(out, d)
	}
	return out
}

// A horizon prefetches: the service is asked once for a chunk of
// history rather than once per session.
//
// Without it, a backtest that walks the calendar asks the service for
// one more bar per symbol per day, and the service's per-symbol work -
// it reads a file per ticker-year - is paid again on every day of the
// run.
func TestMarket_HorizonPrefetchesInsteadOfAskingEverySession(t *testing.T) {
	dates := tradingDays(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), 300)
	svc := &batchService{dates: dates}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New()).
		WithHorizon(dates[len(dates)-1])

	for _, d := range dates[200:300] {
		got, err := m.BarsBatch(context.Background(), []string{"AAPL"}, 200, d)
		if err != nil {
			t.Fatal(err)
		}
		if len(got["AAPL"]) != 200 {
			t.Fatalf("%s: got %d bars, want 200", d.Format("2006-01-02"), len(got["AAPL"]))
		}
	}

	// A hundred sessions inside one chunk of history: the service is
	// asked a handful of times, not a hundred.
	if batches := len(svc.requested()); batches > 5 {
		t.Errorf("the service was asked %d times for 100 sessions, want a handful", batches)
	}
}

// A prefetch reaches ahead of the session, but the series a caller is
// given never does: the bars end at the session the caller asked for.
func TestMarket_HorizonPrefetchDoesNotReachPastTheSession(t *testing.T) {
	dates := tradingDays(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), 300)
	svc := &batchService{dates: dates}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New()).
		WithHorizon(dates[len(dates)-1])

	for _, d := range dates[200:300] {
		got, err := m.BarsBatch(context.Background(), []string{"AAPL"}, 200, d)
		if err != nil {
			t.Fatal(err)
		}
		bars := got["AAPL"]
		if len(bars) == 0 {
			t.Fatalf("%s: no bars", d.Format("2006-01-02"))
		}
		last := bars[len(bars)-1]
		if last.Timestamp.Format("2006-01-02") != d.Format("2006-01-02") {
			t.Errorf("%s: the newest bar is %s, want the session's own bar",
				d.Format("2006-01-02"), last.Timestamp.Format("2006-01-02"))
		}
	}
}

// A symbol the adapter has never seen is fetched on the spot.
//
// The prefetch covers the names a backtest already knows about. A name
// that joins the universe later has no cache entry, so it is asked for
// - and only it is: the names the cache covers are not asked for again.
func TestMarket_ASymbolTheAdapterHasNeverSeenIsFetched(t *testing.T) {
	dates := tradingDays(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), 300)
	svc := &batchService{dates: dates}
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	m := clients.NewMarket(marketdata.NewClient(srv.URL), published.New()).
		WithHorizon(dates[len(dates)-1])

	// The first session warms the cache for AAPL.
	if _, err := m.BarsBatch(context.Background(), []string{"AAPL"}, 200, dates[200]); err != nil {
		t.Fatal(err)
	}
	before := len(svc.requested())

	// A new name joins the universe.
	got, err := m.BarsBatch(context.Background(), []string{"AAPL", "TSLA"}, 200, dates[200])
	if err != nil {
		t.Fatal(err)
	}
	if len(got["TSLA"]) != 200 {
		t.Fatalf("TSLA: got %d bars, want 200", len(got["TSLA"]))
	}

	batches := svc.requested()
	if len(batches) <= before {
		t.Fatal("the new symbol was not fetched")
	}
	last := batches[len(batches)-1]
	if len(last) != 1 || last[0] != "TSLA" {
		t.Errorf("the last request asked for %v, want only TSLA", last)
	}
}
