package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/marcuspeh/trade_recorder/sdk/go"
	"github.com/marcuspeh/trading-framework/app"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/config"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/tracker"
)

type appTrackerRequest struct {
	Method   string
	Path     string
	RawQuery string
	Body     []byte
}

type appTrackerServer struct {
	mu       sync.Mutex
	requests []appTrackerRequest
	srv      *httptest.Server
}

func newAppTrackerServer(t *testing.T) *appTrackerServer {
	t.Helper()
	s := &appTrackerServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, appTrackerRequest{
			Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Body: body,
		})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/trackers/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/v1/trackers/")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "tracker-1", "key": key, "mode": "backtest"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/entries"):
			_ = json.NewEncoder(w).Encode(map[string]any{"entries": []any{}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/entries"):
			var in sdk.EntryRequest
			_ = json.Unmarshal(body, &in)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(sdk.EntryResponse{Entry: sdk.Entry{
				ID: "entry-1", OrderRef: in.OrderRef, Symbol: in.Symbol, Side: in.Side,
				Quantity: in.Quantity, RemainingQuantity: in.Quantity,
				EntryPrice: in.Price, EntryTime: in.ExecutedAt,
			}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exits"):
			_ = json.NewEncoder(w).Encode(map[string]any{"allocations": []any{}, "created": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *appTrackerServer) snapshot() []appTrackerRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]appTrackerRequest(nil), s.requests...)
}

func (s *appTrackerServer) find(t *testing.T, method, suffix string) appTrackerRequest {
	t.Helper()
	for _, r := range s.snapshot() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			return r
		}
	}
	t.Fatalf("no %s request ending in %q; saw %+v", method, suffix, s.snapshot())
	return appTrackerRequest{}
}

func decodeTrackerBody(t *testing.T, r appTrackerRequest, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decode %s %s: %v (body=%s)", r.Method, r.Path, err, r.Body)
	}
}

func trackerBacktestJob(_ job.Context, date time.Time) ([]order.Order, error) {
	if date.Day() == 2 {
		limit, sl, tp := 100.0, 90.0, 120.0
		return []order.Order{{
			ID: "brk-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10,
			Type: order.Limit, Limit: &limit, StopLoss: &sl, TakeProfit: &tp,
		}}, nil
	}
	return []order.Order{{
		ID: "exit-1", Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Market,
	}}, nil
}

// A backtest with WithTracker upserts the tracker metadata at run start
// and fans fills out to both the tearsheet and the tracker adapter: the
// bracket intent's levels reach the tracker entry, and the next plain
// sell is classified as a MANUAL exit.
func TestApp_BacktestTrackerWiringAndMeta(t *testing.T) {
	srv := newAppTrackerServer(t)
	dir := t.TempDir()
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)

	bars := clients.NewStaticBars(map[string][]order.Bar{
		"AAPL": {
			{Timestamp: start, Open: 99, High: 101, Low: 98, Close: 100, Volume: 1000},
			{Timestamp: end, Open: 100, High: 105, Low: 95, Close: 102, Volume: 1000},
		},
	})

	adapter := tracker.New(tracker.Config{
		BaseURL:    srv.srv.URL,
		TrackerKey: "backtest:run-test",
		Mode:       "backtest",
	})
	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start: start, End: end, StartingCash: 10_000,
		}),
		app.WithMarketClient(bars),
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(config.NewMap(map[string]string{
			"max_positions": "3",
			"lookback":      "20",
		})),
		app.WithTearsheetDir(dir),
		app.WithStrategyID("momentum"),
		app.WithTracker(adapter),
	)
	if err := a.RegisterJob(job.Job{
		Name: "trade", Time: job.Time(16, 0), Handler: trackerBacktestJob,
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatalf("run: %v", err)
	}

	put := srv.find(t, http.MethodPut, "/backtest:run-test")
	if put.Path != "/api/v1/trackers/backtest:run-test" {
		t.Errorf("upsert path = %q", put.Path)
	}
	var upsert sdk.TrackerUpsertRequest
	decodeTrackerBody(t, put, &upsert)
	if upsert.Mode != "backtest" || upsert.Name != "momentum" {
		t.Errorf("mode/name = %q/%q, want backtest/momentum", upsert.Mode, upsert.Name)
	}
	if upsert.StrategyName == nil || *upsert.StrategyName != "momentum" {
		t.Errorf("strategy_name = %v, want momentum", upsert.StrategyName)
	}
	if upsert.RunID == nil || *upsert.RunID == "" {
		t.Errorf("run_id = %v, want non-empty", upsert.RunID)
	}
	if !upsert.StartedAt.Equal(start) {
		t.Errorf("started_at = %v, want %v", upsert.StartedAt, start)
	}
	if upsert.EndedAt == nil || !upsert.EndedAt.Equal(end) {
		t.Errorf("ended_at = %v, want %v", upsert.EndedAt, end)
	}
	if upsert.BrokerAccount != nil {
		t.Errorf("broker_account = %v, want omitted for backtest", *upsert.BrokerAccount)
	}
	meta, ok := upsert.Meta.(map[string]any)
	if !ok {
		t.Fatalf("meta = %#v, want object", upsert.Meta)
	}
	rng, ok := meta["backtest_range"].(map[string]any)
	if !ok || rng["start"] != "2024-01-02T00:00:00Z" || rng["end"] != "2024-01-03T00:00:00Z" {
		t.Errorf("meta.backtest_range = %#v", meta["backtest_range"])
	}
	cfgSnap, ok := meta["config"].(map[string]any)
	if !ok || cfgSnap["max_positions"] != "3" || cfgSnap["lookback"] != "20" {
		t.Errorf("meta.config = %#v", meta["config"])
	}

	seed := srv.find(t, http.MethodGet, "/entries")
	if !strings.Contains(seed.RawQuery, "status=OPEN%2CPARTIALLY_CLOSED") {
		t.Errorf("seed query = %q", seed.RawQuery)
	}

	entryReq := srv.find(t, http.MethodPost, "/entries")
	var entry sdk.EntryRequest
	decodeTrackerBody(t, entryReq, &entry)
	if entry.Symbol != "AAPL" || entry.Side != "LONG" || entry.Quantity != 10 || entry.Price != 100 {
		t.Errorf("entry = %+v", entry)
	}
	if entry.StopLoss == nil || *entry.StopLoss != 90 || entry.TakeProfit == nil || *entry.TakeProfit != 120 {
		t.Errorf("entry levels = sl %v tp %v, want 90/120", entry.StopLoss, entry.TakeProfit)
	}
	if entry.OrderRef != "brk-1" || entry.Source != "backtest" || !strings.HasPrefix(entry.ExternalID, "bt:brk-1:") {
		t.Errorf("entry identity = %+v", entry)
	}

	exitReq := srv.find(t, http.MethodPost, "/exits")
	var exit sdk.ExitRequest
	decodeTrackerBody(t, exitReq, &exit)
	if exit.Quantity != 10 || exit.Reason != "MANUAL" || exit.Symbol != "AAPL" || exit.OrderRef != "" {
		t.Errorf("exit = %+v, want qty 10 MANUAL AAPL no order_ref", exit)
	}
	if exit.Source != "backtest" {
		t.Errorf("exit source = %q, want backtest", exit.Source)
	}

	// The tearsheet sink still received the fill alongside the tracker.
	page, err := os.ReadFile(filepath.Join(dir, "momentum-backtest-2024-01-02_to-2024-01-03.html"))
	if err != nil {
		t.Fatalf("read tearsheet: %v", err)
	}
	if !strings.Contains(string(page), "AAPL") {
		t.Error("tearsheet does not carry the fanned-out fill")
	}
}

// A disabled tracker adapter (empty TRACKER_URL) leaves the app's
// behavior unchanged: no sinks are wrapped and the run still produces
// its tearsheet.
func TestApp_WithDisabledTrackerIsNoOp(t *testing.T) {
	for _, tc := range []struct {
		name string
		opt  app.Option
	}{
		{"disabled", app.WithTracker(tracker.New(tracker.Config{}))},
		{"nil", app.WithTracker(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a := app.NewApp(
				app.WithCalendarProvider(published.New()),
				app.WithBacktest(app.BacktestConfig{
					Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
					End:          time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
					StartingCash: 10_000,
				}),
				app.WithMarketClient(bars()),
				app.WithUniverseClient(fakeUniverse{}),
				app.WithConfigClient(fakeConfig{}),
				app.WithTearsheetDir(dir),
				tc.opt,
			)
			if err := a.RegisterJob(job.Job{
				Name: "trade", Time: job.Time(16, 0), Handler: buysOnTheFirstDayAndSellsOnTheSecond,
			}); err != nil {
				t.Fatal(err)
			}
			if err := a.Run(); err != nil {
				t.Fatalf("run: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "backtest-2024-01-02_to-2024-01-03.html")); err != nil {
				t.Errorf("tearsheet missing: %v", err)
			}
		})
	}
}

// An enabled adapter's SDK worker is closed even when resolve() fails
// before the run starts.
func TestApp_WithTrackerClosesAdapterOnResolveFailure(t *testing.T) {
	srv := newAppTrackerServer(t)
	adapter := tracker.New(tracker.Config{
		BaseURL:    srv.srv.URL,
		TrackerKey: "test:resolve-fail",
		Mode:       "backtest",
	})
	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
		}),
		// No market client: resolveBacktest fails.
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(fakeConfig{}),
		app.WithTracker(adapter),
	)
	if err := a.Run(); err == nil {
		t.Fatal("expected a resolve error")
	}
	if adapter.Enabled() {
		t.Error("adapter still enabled after a failed resolve; SDK worker leaked")
	}
	if got := len(srv.snapshot()); got != 0 {
		t.Errorf("failed resolve made %d tracker requests, want 0", got)
	}
}
