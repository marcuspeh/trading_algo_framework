package tracker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/marcuspeh/trade_recorder/sdk/go"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/tracker"
)

type testRequest struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     []byte
}

type testTrackerServer struct {
	t           *testing.T
	srv         *httptest.Server
	mu          sync.Mutex
	requests    []testRequest
	events      chan testRequest
	seeded      []sdk.Entry
	entrySeq    int
	entryPrefix string
}

func newTestTrackerServer(t *testing.T) *testTrackerServer {
	t.Helper()
	s := &testTrackerServer{
		t:           t,
		events:      make(chan testRequest, 256),
		entryPrefix: "entry",
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *testTrackerServer) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	req := testRequest{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Header:   r.Header.Clone(),
		Body:     body,
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	s.events <- req

	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(path, "/api/v1/trackers/"):
		key := strings.TrimPrefix(path, "/api/v1/trackers/")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            "tracker-1",
			"key":           key,
			"mode":          "live",
			"base_currency": "USD",
		})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/entries"):
		entries := s.seeded
		if entries == nil {
			entries = []sdk.Entry{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": entries})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/entries"):
		var in sdk.EntryRequest
		_ = json.Unmarshal(body, &in)
		s.mu.Lock()
		s.entrySeq++
		id := fmt.Sprintf("%s-%d", s.entryPrefix, s.entrySeq)
		s.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(sdk.EntryResponse{Entry: sdk.Entry{
			ID:                id,
			TrackerID:         "tracker-1",
			OrderRef:          in.OrderRef,
			Symbol:            in.Symbol,
			Side:              in.Side,
			Quantity:          in.Quantity,
			RemainingQuantity: in.Quantity,
			EntryPrice:        in.Price,
			EntryTime:         in.ExecutedAt,
		}})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/exits"):
		_ = json.NewEncoder(w).Encode(map[string]any{"allocations": []any{}, "created": true})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/api/v1/entries/"):
		id := strings.TrimPrefix(path, "/api/v1/entries/")
		_ = json.NewEncoder(w).Encode(sdk.EntryResponse{Entry: sdk.Entry{ID: id}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *testTrackerServer) nextRequest(t *testing.T) testRequest {
	t.Helper()
	select {
	case r := <-s.events:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a tracker request")
		return testRequest{}
	}
}

func (s *testTrackerServer) waitFor(t *testing.T, method, pathSuffix string) testRequest {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case r := <-s.events:
			if r.Method == method && strings.HasSuffix(r.Path, pathSuffix) {
				return r
			}
			t.Fatalf("unexpected request %s %s while waiting for %s %s",
				r.Method, r.Path, method, pathSuffix)
		case <-deadline:
			t.Fatalf("timed out waiting for %s %s", method, pathSuffix)
			return testRequest{}
		}
	}
}

func (s *testTrackerServer) expectStartup(t *testing.T) {
	t.Helper()
	put := s.nextRequest(t)
	if put.Method != http.MethodPut || !strings.HasPrefix(put.Path, "/api/v1/trackers/") {
		t.Fatalf("first startup request = %s %s, want PUT tracker upsert", put.Method, put.Path)
	}
	get := s.nextRequest(t)
	if get.Method != http.MethodGet || !strings.HasSuffix(get.Path, "/entries") {
		t.Fatalf("second startup request = %s %s, want GET open entries", get.Method, get.Path)
	}
}

func (s *testTrackerServer) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func startAdapter(t *testing.T, srv *testTrackerServer, cfg tracker.Config) *tracker.Adapter {
	t.Helper()
	if cfg.Client == nil && cfg.BaseURL == "" {
		cfg.BaseURL = srv.srv.URL
	}
	if cfg.TrackerKey == "" {
		cfg.TrackerKey = "test:key"
	}
	if cfg.Mode == "" {
		cfg.Mode = "backtest"
	}
	a := tracker.New(cfg)
	if !a.Enabled() {
		t.Fatal("adapter is disabled")
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("close adapter: %v", err)
		}
	})
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("start adapter: %v", err)
	}
	srv.expectStartup(t)
	return a
}

func decodeInto(t *testing.T, r testRequest, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decode %s %s body %q: %v", r.Method, r.Path, r.Body, err)
	}
}

func wantPtr(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = nil, want %v", name, want)
		return
	}
	if *got != want {
		t.Errorf("%s = %v, want %v", name, *got, want)
	}
}

func ptr(v float64) *float64 { return &v }

func TestAdapter_DisabledNoOp(t *testing.T) {
	t.Setenv("TRACKER_URL", "")
	t.Setenv("TRACKER_KEY", "")
	t.Setenv("TRACKER_TIMEOUT", "")

	for name, a := range map[string]*tracker.Adapter{
		"env":  tracker.NewFromEnv(),
		"zero": tracker.New(tracker.Config{}),
		"nil":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			if a != nil && a.Enabled() {
				t.Fatal("expected disabled adapter")
			}
			a.OnOrder(order.Order{ID: "o-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10})
			a.OnFill(order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100})
			if err := a.Start(context.Background()); err != nil {
				t.Fatalf("Start on disabled adapter = %v, want nil", err)
			}
			if err := a.UpdateLevels("o-1", ptr(90), ptr(110)); err != nil {
				t.Fatalf("UpdateLevels on disabled adapter = %v, want nil", err)
			}
			if _, ok := a.EntryID("o-1"); ok {
				t.Fatal("disabled adapter returned an entry id")
			}
			if err := a.Close(); err != nil {
				t.Fatalf("Close on disabled adapter = %v", err)
			}
		})
	}

	// A disabled injected client receives no calls at all.
	fc := &countingDisabledClient{}
	a := tracker.New(tracker.Config{Client: fc})
	if a.Enabled() {
		t.Fatal("adapter with disabled client should be disabled")
	}
	a.OnOrder(order.Order{ID: "o-1", Symbol: "AAPL", Side: order.Buy, Quantity: 1})
	a.OnFill(order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 1})
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if err := a.UpdateLevels("o-1", nil, nil); err != nil {
		t.Fatalf("UpdateLevels = %v", err)
	}
	_ = a.Close()
	if got := atomic.LoadInt32(&fc.calls); got != 0 {
		t.Errorf("disabled client received %d calls, want 0", got)
	}
}

type countingDisabledClient struct{ calls int32 }

func (c *countingDisabledClient) Enabled() bool {
	return false
}
func (c *countingDisabledClient) UpsertTracker(string, sdk.TrackerUpsertRequest, func(sdk.Tracker, error)) {
	atomic.AddInt32(&c.calls, 1)
}
func (c *countingDisabledClient) CreateEntry(string, sdk.EntryRequest, func(sdk.EntryResponse, error)) {
	atomic.AddInt32(&c.calls, 1)
}
func (c *countingDisabledClient) CreateExit(string, sdk.ExitRequest, func(sdk.ExitResponse, error)) {
	atomic.AddInt32(&c.calls, 1)
}
func (c *countingDisabledClient) UpdateLevels(string, *float64, *float64, func(sdk.EntryResponse, error)) {
	atomic.AddInt32(&c.calls, 1)
}
func (c *countingDisabledClient) ListOpenEntries(context.Context, string) ([]sdk.Entry, error) {
	atomic.AddInt32(&c.calls, 1)
	return nil, nil
}
func (c *countingDisabledClient) Close() error {
	atomic.AddInt32(&c.calls, 1)
	return nil
}

func TestAdapter_MetaUpsertAndSeedAtStart(t *testing.T) {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC)

	srv := newTestTrackerServer(t)
	srv.seeded = []sdk.Entry{
		{ID: "e1", Symbol: "AAPL", Side: "LONG", Quantity: 10, RemainingQuantity: 10},
		{ID: "e2", Symbol: "AAPL", Side: "LONG", Quantity: 4, RemainingQuantity: 2},
		{ID: "e3", Symbol: "MSFT", Side: "SHORT", Quantity: 5, RemainingQuantity: 5},
	}

	a := tracker.New(tracker.Config{
		BaseURL:       srv.srv.URL,
		Key:           "sdk-key",
		TrackerKey:    "backtest:run-42",
		Mode:          "backtest",
		Name:          "Momentum BT",
		StrategyName:  "momentum",
		RunID:         "run-42",
		BrokerAccount: "DU12345",
		BaseCurrency:  "USD",
		StartedAt:     start,
		EndedAt:       &end,
		Meta: map[string]any{
			"backtest_range": map[string]string{
				"start": "2024-01-02T00:00:00Z",
				"end":   "2024-01-04T00:00:00Z",
			},
			"config": map[string]string{"max_positions": "5"},
		},
	})
	t.Cleanup(func() { _ = a.Close() })
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	put := srv.nextRequest(t)
	if put.Method != http.MethodPut || put.Path != "/api/v1/trackers/backtest:run-42" {
		t.Fatalf("upsert request = %s %s, want PUT /api/v1/trackers/backtest:run-42", put.Method, put.Path)
	}
	if got := put.Header.Get("X-Actor"); got != "framework" {
		t.Errorf("X-Actor = %q, want framework", got)
	}
	if got := put.Header.Get("X-API-Key"); got != "sdk-key" {
		t.Errorf("X-API-Key = %q, want sdk-key", got)
	}
	var body sdk.TrackerUpsertRequest
	decodeInto(t, put, &body)
	if body.Mode != "backtest" || body.Name != "Momentum BT" {
		t.Errorf("mode/name = %q/%q", body.Mode, body.Name)
	}
	if body.StrategyName == nil || *body.StrategyName != "momentum" {
		t.Errorf("strategy_name = %v, want momentum", body.StrategyName)
	}
	if body.RunID == nil || *body.RunID != "run-42" {
		t.Errorf("run_id = %v, want run-42", body.RunID)
	}
	if body.BrokerAccount == nil || *body.BrokerAccount != "DU12345" {
		t.Errorf("broker_account = %v, want DU12345", body.BrokerAccount)
	}
	if body.BaseCurrency != "USD" {
		t.Errorf("base_currency = %q, want USD", body.BaseCurrency)
	}
	if !body.StartedAt.Equal(start) {
		t.Errorf("started_at = %v, want %v", body.StartedAt, start)
	}
	if body.EndedAt == nil || !body.EndedAt.Equal(end) {
		t.Errorf("ended_at = %v, want %v", body.EndedAt, end)
	}
	meta, ok := body.Meta.(map[string]any)
	if !ok {
		t.Fatalf("meta = %#v, want an object", body.Meta)
	}
	rng, ok := meta["backtest_range"].(map[string]any)
	if !ok || rng["start"] != "2024-01-02T00:00:00Z" || rng["end"] != "2024-01-04T00:00:00Z" {
		t.Errorf("meta.backtest_range = %#v", meta["backtest_range"])
	}
	cfgMeta, ok := meta["config"].(map[string]any)
	if !ok || cfgMeta["max_positions"] != "5" {
		t.Errorf("meta.config = %#v", meta["config"])
	}

	get := srv.nextRequest(t)
	if get.Method != http.MethodGet || get.Path != "/api/v1/trackers/tracker-1/entries" {
		t.Fatalf("seed request = %s %s, want GET /api/v1/trackers/tracker-1/entries", get.Method, get.Path)
	}
	if !strings.Contains(get.RawQuery, "status=OPEN%2CPARTIALLY_CLOSED") {
		t.Errorf("seed query = %q, want status=OPEN,PARTIALLY_CLOSED", get.RawQuery)
	}

	// Seeded positions: AAPL long 10+2=12, MSFT short 5.
	fillTime := time.Date(2024, 1, 3, 16, 0, 0, 0, time.UTC)
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 4, Price: 105,
		Time: fillTime, Commission: 1, OrderRef: "seed-exit", ExternalID: "exec-1",
	})
	exit := srv.waitFor(t, http.MethodPost, "/exits")
	var exitBody sdk.ExitRequest
	decodeInto(t, exit, &exitBody)
	if exitBody.Quantity != 4 || exitBody.Symbol != "AAPL" || exitBody.Reason != "MANUAL" {
		t.Errorf("seeded AAPL exit = %+v, want qty 4 MANUAL AAPL", exitBody)
	}
	if exitBody.OrderRef != "" || exitBody.EntryID != "" {
		t.Errorf("plain exit order_ref/entry_id = %q/%q, want empty", exitBody.OrderRef, exitBody.EntryID)
	}
	if exitBody.Source != "backtest" || exitBody.ExternalID != "exec-1" {
		t.Errorf("exit source/external_id = %q/%q", exitBody.Source, exitBody.ExternalID)
	}

	a.OnFill(order.Fill{
		Symbol: "MSFT", Side: order.Buy, Quantity: 5, Price: 50,
		Time: fillTime, OrderRef: "seed-exit-2", ExternalID: "exec-2",
	})
	exit = srv.waitFor(t, http.MethodPost, "/exits")
	var exitBody2 sdk.ExitRequest
	decodeInto(t, exit, &exitBody2)
	if exitBody2.Quantity != 5 || exitBody2.Symbol != "MSFT" || exitBody2.Reason != "MANUAL" {
		t.Errorf("seeded MSFT exit = %+v, want qty 5 MANUAL MSFT", exitBody2)
	}
}

func TestAdapter_BracketEntryAndExitClassification(t *testing.T) {
	t.Run("long", func(t *testing.T) {
		srv := newTestTrackerServer(t)
		a := startAdapter(t, srv, tracker.Config{Mode: "live", TrackerKey: "live:test"})

		limit, sl, tp := 100.0, 95.0, 110.0
		a.OnOrder(order.Order{
			ID: "brk-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10,
			Type: order.Limit, Limit: &limit, StopLoss: &sl, TakeProfit: &tp,
		})

		t1 := time.Date(2024, 2, 1, 15, 30, 0, 0, time.UTC)
		a.OnFill(order.Fill{
			Symbol: "AAPL", Side: order.Buy, Quantity: 4, Price: 100,
			Time: t1, Commission: 1.5, OrderRef: "brk-1", ExternalID: "exec-1",
		})
		req := srv.waitFor(t, http.MethodPost, "/entries")
		var entry sdk.EntryRequest
		decodeInto(t, req, &entry)
		if entry.Symbol != "AAPL" || entry.Side != "LONG" || entry.Quantity != 4 || entry.Price != 100 {
			t.Errorf("entry = %+v", entry)
		}
		wantPtr(t, "stop_loss", entry.StopLoss, 95)
		wantPtr(t, "take_profit", entry.TakeProfit, 110)
		if entry.OrderRef != "brk-1" || entry.ExternalID != "exec-1" || entry.Source != "live" {
			t.Errorf("entry identity = %+v", entry)
		}
		if entry.Commission != 1.5 || !entry.ExecutedAt.Equal(t1) {
			t.Errorf("entry commission/time = %v/%v", entry.Commission, entry.ExecutedAt)
		}

		// A partial entry fill keeps the intent: the second lot still
		// carries the bracket's SL/TP.
		a.OnFill(order.Fill{
			Symbol: "AAPL", Side: order.Buy, Quantity: 6, Price: 101,
			Time: t1.Add(time.Minute), Commission: 0.5, OrderRef: "brk-1", ExternalID: "exec-2",
		})
		req = srv.waitFor(t, http.MethodPost, "/entries")
		var partial sdk.EntryRequest
		decodeInto(t, req, &partial)
		if partial.Quantity != 6 || partial.Side != "LONG" {
			t.Errorf("partial entry = %+v", partial)
		}
		wantPtr(t, "partial stop_loss", partial.StopLoss, 95)
		wantPtr(t, "partial take_profit", partial.TakeProfit, 110)

		// The opposite-side fill on the same order_ref is the exit leg;
		// reason is omitted so the tracker infers it.
		t2 := t1.Add(time.Hour)
		a.OnFill(order.Fill{
			Symbol: "AAPL", Side: order.Sell, Quantity: 10, Price: 110,
			Time: t2, Commission: 2, OrderRef: "brk-1", ExternalID: "exec-3",
		})
		req = srv.waitFor(t, http.MethodPost, "/exits")
		var exit sdk.ExitRequest
		decodeInto(t, req, &exit)
		if exit.Quantity != 10 || exit.Price != 110 || exit.Symbol != "AAPL" {
			t.Errorf("exit = %+v", exit)
		}
		if exit.Reason != "" || exit.EntryID != "" {
			t.Errorf("bracket exit reason/entry_id = %q/%q, want omitted", exit.Reason, exit.EntryID)
		}
		if exit.OrderRef != "brk-1" || exit.ExternalID != "exec-3" ||
			exit.Source != "live" || exit.Commission != 2 || !exit.ExecutedAt.Equal(t2) {
			t.Errorf("exit identity = %+v", exit)
		}

		// The intent was evicted by the exit: another fill with the
		// same ref is classified plainly (flat position -> short entry,
		// with no SL/TP) rather than as a bracket entry or exit.
		a.OnFill(order.Fill{
			Symbol: "AAPL", Side: order.Sell, Quantity: 2, Price: 105,
			Time: t2.Add(time.Minute), OrderRef: "brk-1", ExternalID: "exec-4",
		})
		req = srv.waitFor(t, http.MethodPost, "/entries")
		var after sdk.EntryRequest
		decodeInto(t, req, &after)
		if after.Side != "SHORT" || after.Quantity != 2 || after.OrderRef != "brk-1" {
			t.Errorf("post-exit fill entry = %+v", after)
		}
		if after.StopLoss != nil || after.TakeProfit != nil {
			t.Errorf("post-eviction entry carried levels: sl=%v tp=%v", after.StopLoss, after.TakeProfit)
		}
	})

	t.Run("short", func(t *testing.T) {
		srv := newTestTrackerServer(t)
		a := startAdapter(t, srv, tracker.Config{Mode: "backtest", TrackerKey: "backtest:short"})

		limit, sl, tp := 100.0, 105.0, 90.0
		a.OnOrder(order.Order{
			ID: "brk-short", Symbol: "NVDA", Side: order.Sell, Quantity: 5,
			Type: order.Limit, Limit: &limit, StopLoss: &sl, TakeProfit: &tp,
		})
		now := time.Date(2024, 2, 2, 21, 0, 0, 0, time.UTC)
		a.OnFill(order.Fill{
			Symbol: "NVDA", Side: order.Sell, Quantity: 5, Price: 100,
			Time: now, OrderRef: "brk-short", ExternalID: "s-1",
		})
		req := srv.waitFor(t, http.MethodPost, "/entries")
		var entry sdk.EntryRequest
		decodeInto(t, req, &entry)
		if entry.Side != "SHORT" || entry.Symbol != "NVDA" || entry.Quantity != 5 {
			t.Errorf("short entry = %+v", entry)
		}
		wantPtr(t, "short stop_loss", entry.StopLoss, 105)
		wantPtr(t, "short take_profit", entry.TakeProfit, 90)
		if entry.Source != "backtest" {
			t.Errorf("source = %q, want backtest", entry.Source)
		}

		a.OnFill(order.Fill{
			Symbol: "NVDA", Side: order.Buy, Quantity: 5, Price: 90,
			Time: now.Add(time.Hour), OrderRef: "brk-short", ExternalID: "s-2",
		})
		req = srv.waitFor(t, http.MethodPost, "/exits")
		var exit sdk.ExitRequest
		decodeInto(t, req, &exit)
		if exit.Reason != "" || exit.OrderRef != "brk-short" || exit.Quantity != 5 {
			t.Errorf("short bracket exit = %+v", exit)
		}
	})
}

func TestAdapter_PlainFillClassification(t *testing.T) {
	srv := newTestTrackerServer(t)
	a := startAdapter(t, srv, tracker.Config{Mode: "backtest", TrackerKey: "backtest:plain"})

	// A non-bracket order intent does not turn a plain fill into an
	// entry: it is classified against the tracked position (flat ->
	// short entry, no SL/TP).
	a.OnOrder(order.Order{ID: "plain-1", Symbol: "MSFT", Side: order.Sell, Quantity: 5, Type: order.Market})
	t0 := time.Date(2024, 3, 1, 15, 0, 0, 0, time.UTC)
	a.OnFill(order.Fill{
		Symbol: "MSFT", Side: order.Sell, Quantity: 5, Price: 20,
		Time: t0, OrderRef: "plain-1", ExternalID: "m-1",
	})
	req := srv.waitFor(t, http.MethodPost, "/entries")
	var entry sdk.EntryRequest
	decodeInto(t, req, &entry)
	if entry.Side != "SHORT" || entry.OrderRef != "plain-1" || entry.StopLoss != nil || entry.TakeProfit != nil {
		t.Errorf("plain short entry = %+v", entry)
	}

	// AAPL: buy 10 -> entry; buy 5 -> same-side entry; sells reduce
	// as MANUAL exits with symbol only (no order_ref).
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100, Commission: 1,
		Time: t0, OrderRef: "p1", ExternalID: "f1",
	})
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "LONG" || entry.Quantity != 10 || entry.OrderRef != "p1" ||
		entry.ExternalID != "f1" || entry.Source != "backtest" ||
		entry.StopLoss != nil || entry.TakeProfit != nil || entry.Commission != 1 {
		t.Errorf("entry p1 = %+v", entry)
	}

	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Buy, Quantity: 5, Price: 101,
		Time: t0.Add(time.Minute), OrderRef: "p2", ExternalID: "f2",
	})
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "LONG" || entry.Quantity != 5 || entry.OrderRef != "p2" {
		t.Errorf("same-side add p2 = %+v", entry)
	}

	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 4, Price: 105,
		Time: t0.Add(2 * time.Minute), OrderRef: "p3", ExternalID: "f3",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	var exit sdk.ExitRequest
	decodeInto(t, req, &exit)
	if exit.Quantity != 4 || exit.Reason != "MANUAL" || exit.Symbol != "AAPL" || exit.OrderRef != "" {
		t.Errorf("reducing exit p3 = %+v", exit)
	}
	if exit.EntryID != "" || exit.ExternalID != "f3" || exit.Source != "backtest" {
		t.Errorf("exit p3 identity = %+v", exit)
	}

	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 6, Price: 104,
		Time: t0.Add(3 * time.Minute), OrderRef: "p4", ExternalID: "f4",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	exit = sdk.ExitRequest{}
	decodeInto(t, req, &exit)
	if exit.Quantity != 6 || exit.Reason != "MANUAL" || exit.OrderRef != "" {
		t.Errorf("reducing exit p4 = %+v", exit)
	}

	// Close-and-reverse: long 5 -> sell 8 splits into exit 5 (MANUAL)
	// then short entry 3.
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 8, Price: 99, Commission: 8,
		Time: t0.Add(4 * time.Minute), OrderRef: "p5", ExternalID: "f5",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	exit = sdk.ExitRequest{}
	decodeInto(t, req, &exit)
	if exit.Quantity != 5 || exit.Reason != "MANUAL" || exit.Symbol != "AAPL" || exit.OrderRef != "" {
		t.Errorf("close-and-reverse exit = %+v", exit)
	}
	if exit.ExternalID != "f5" || exit.Commission != 5 || exit.Price != 99 {
		t.Errorf("close-and-reverse exit terms = %+v", exit)
	}
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "SHORT" || entry.Quantity != 3 || entry.OrderRef != "p5" || entry.ExternalID != "f5" {
		t.Errorf("close-and-reverse entry = %+v", entry)
	}
	if entry.Commission != 3 || entry.Price != 99 || entry.StopLoss != nil || entry.TakeProfit != nil {
		t.Errorf("close-and-reverse entry terms = %+v", entry)
	}

	// Same-side add while short: sell 2 -> short entry.
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 2, Price: 98,
		Time: t0.Add(5 * time.Minute), OrderRef: "p6", ExternalID: "f6",
	})
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "SHORT" || entry.Quantity != 2 || entry.OrderRef != "p6" {
		t.Errorf("short add p6 = %+v", entry)
	}

	// Close-and-reverse the other way: short 5 -> buy 7 splits into
	// exit 5 (MANUAL) then long entry 2.
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Buy, Quantity: 7, Price: 97, Commission: 7,
		Time: t0.Add(6 * time.Minute), OrderRef: "p7", ExternalID: "f7",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	exit = sdk.ExitRequest{}
	decodeInto(t, req, &exit)
	if exit.Quantity != 5 || exit.Reason != "MANUAL" || exit.OrderRef != "" || exit.Commission != 5 {
		t.Errorf("reverse exit p7 = %+v", exit)
	}
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "LONG" || entry.Quantity != 2 || entry.OrderRef != "p7" || entry.Commission != 2 {
		t.Errorf("reverse entry p7 = %+v", entry)
	}

	// Close the remaining long 2: plain exit with symbol only.
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 2, Price: 96,
		Time: t0.Add(7 * time.Minute), OrderRef: "p8", ExternalID: "f8",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	exit = sdk.ExitRequest{}
	decodeInto(t, req, &exit)
	if exit.Quantity != 2 || exit.Reason != "MANUAL" || exit.OrderRef != "" {
		t.Errorf("final exit p8 = %+v", exit)
	}
}

func TestAdapter_IntentTTLAndPartialEntryRetention(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2024, 4, 1, 13, 30, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	srv := newTestTrackerServer(t)
	a := startAdapter(t, srv, tracker.Config{
		Mode:       "backtest",
		TrackerKey: "backtest:ttl",
		IntentTTL:  10 * time.Minute,
		Now:        getNow,
	})

	sl, tp := 95.0, 110.0
	// Expire: an intent with no fill is evicted after the TTL, and the
	// fill falls back to plain classification (flat -> entry, no SL/TP).
	a.OnOrder(order.Order{
		ID: "stale", Symbol: "AAPL", Side: order.Buy, Quantity: 5,
		Type: order.Limit, Limit: ptr(100), StopLoss: &sl, TakeProfit: &tp,
	})
	advance(10 * time.Minute)
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Buy, Quantity: 5, Price: 100,
		Time: getNow(), OrderRef: "stale", ExternalID: "t-expired",
	})
	req := srv.waitFor(t, http.MethodPost, "/entries")
	var entry sdk.EntryRequest
	decodeInto(t, req, &entry)
	if entry.Side != "LONG" || entry.Quantity != 5 {
		t.Errorf("expired intent entry = %+v", entry)
	}
	if entry.StopLoss != nil || entry.TakeProfit != nil {
		t.Errorf("expired intent kept levels: sl=%v tp=%v", entry.StopLoss, entry.TakeProfit)
	}

	// A filled bracket intent persists past the TTL until its exit leg
	// closes the entered quantity. Partial entry fills accumulate into
	// the same intent, and every lot carries the bracket's SL/TP.
	a.OnOrder(order.Order{
		ID: "keep", Symbol: "MSFT", Side: order.Buy, Quantity: 8,
		Type: order.Limit, Limit: ptr(100), StopLoss: &sl, TakeProfit: &tp,
	})
	advance(9 * time.Minute)
	a.OnFill(order.Fill{
		Symbol: "MSFT", Side: order.Buy, Quantity: 4, Price: 100,
		Time: getNow(), OrderRef: "keep", ExternalID: "t-1",
	})
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Quantity != 4 {
		t.Errorf("first partial entry = %+v", entry)
	}
	wantPtr(t, "partial stop_loss", entry.StopLoss, 95)
	wantPtr(t, "partial take_profit", entry.TakeProfit, 110)

	// A day later, far past the TTL: the filled bracket intent is still
	// alive, so the second partial fill is still a bracket entry.
	advance(24 * time.Hour)
	a.OnFill(order.Fill{
		Symbol: "MSFT", Side: order.Buy, Quantity: 4, Price: 100,
		Time: getNow(), OrderRef: "keep", ExternalID: "t-2",
	})
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "LONG" || entry.Quantity != 4 {
		t.Errorf("second partial entry = %+v", entry)
	}
	wantPtr(t, "second partial stop_loss", entry.StopLoss, 95)
	wantPtr(t, "second partial take_profit", entry.TakeProfit, 110)

	// Another day later, the exit leg is still classified as the bracket
	// exit (order_ref + symbol, reason omitted).
	advance(24 * time.Hour)
	a.OnFill(order.Fill{
		Symbol: "MSFT", Side: order.Sell, Quantity: 8, Price: 110,
		Time: getNow(), OrderRef: "keep", ExternalID: "t-3",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	var exit sdk.ExitRequest
	decodeInto(t, req, &exit)
	if exit.OrderRef != "keep" || exit.Symbol != "MSFT" || exit.Reason != "" || exit.Quantity != 8 {
		t.Errorf("bracket exit after partials = %+v", exit)
	}

	// The exit closed the entered quantity: the intent is evicted, and
	// the same ref on a flat MSFT position falls back to a plain entry.
	a.OnFill(order.Fill{
		Symbol: "MSFT", Side: order.Sell, Quantity: 1, Price: 111,
		Time: getNow(), OrderRef: "keep", ExternalID: "t-4",
	})
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "SHORT" || entry.Quantity != 1 || entry.OrderRef != "keep" {
		t.Errorf("post-exit plain entry = %+v", entry)
	}
	if entry.StopLoss != nil || entry.TakeProfit != nil {
		t.Errorf("post-exit entry kept levels: sl=%v tp=%v", entry.StopLoss, entry.TakeProfit)
	}
}

func TestAdapter_BracketPartialExitRetention(t *testing.T) {
	srv := newTestTrackerServer(t)
	a := startAdapter(t, srv, tracker.Config{
		Mode:       "backtest",
		TrackerKey: "backtest:split-exit",
	})
	sl, tp := 95.0, 110.0
	a.OnOrder(order.Order{
		ID: "brk-split", Symbol: "AAPL", Side: order.Buy, Quantity: 10,
		Type: order.Limit, Limit: ptr(100), StopLoss: &sl, TakeProfit: &tp,
	})
	t0 := time.Date(2024, 6, 3, 15, 0, 0, 0, time.UTC)
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100,
		Time: t0, OrderRef: "brk-split", ExternalID: "split-1",
	})
	req := srv.waitFor(t, http.MethodPost, "/entries")
	var entry sdk.EntryRequest
	decodeInto(t, req, &entry)
	if entry.Side != "LONG" || entry.Quantity != 10 {
		t.Errorf("entry = %+v", entry)
	}
	wantPtr(t, "stop_loss", entry.StopLoss, 95)
	wantPtr(t, "take_profit", entry.TakeProfit, 110)

	// Split exit leg: 6 then 4. Both fills stay in bracket ref-match
	// mode (order_ref + symbol, reason omitted) until the entered
	// quantity is fully closed; the second must not become a plain
	// MANUAL exit matched by symbol FIFO.
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 6, Price: 108,
		Time: t0.Add(time.Hour), OrderRef: "brk-split", ExternalID: "split-2",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	var exit sdk.ExitRequest
	decodeInto(t, req, &exit)
	if exit.Quantity != 6 || exit.OrderRef != "brk-split" || exit.Symbol != "AAPL" || exit.Reason != "" {
		t.Errorf("first partial exit = %+v, want qty 6 bracket exit with order_ref/symbol no reason", exit)
	}

	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 4, Price: 109,
		Time: t0.Add(2 * time.Hour), OrderRef: "brk-split", ExternalID: "split-3",
	})
	req = srv.waitFor(t, http.MethodPost, "/exits")
	exit = sdk.ExitRequest{}
	decodeInto(t, req, &exit)
	if exit.Quantity != 4 || exit.OrderRef != "brk-split" || exit.Symbol != "AAPL" || exit.Reason != "" {
		t.Errorf("second partial exit = %+v, want qty 4 bracket exit with order_ref/symbol no reason", exit)
	}
	if exit.EntryID != "" {
		t.Errorf("bracket exit entry_id = %q, want omitted", exit.EntryID)
	}

	// Entered 10 - exited 6 - exited 4 leaves the tracked position flat,
	// and the final exit evicted the intent: the same ref now falls back
	// to a plain short entry rather than another bracket exit.
	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Sell, Quantity: 2, Price: 105,
		Time: t0.Add(3 * time.Hour), OrderRef: "brk-split", ExternalID: "split-4",
	})
	req = srv.waitFor(t, http.MethodPost, "/entries")
	entry = sdk.EntryRequest{}
	decodeInto(t, req, &entry)
	if entry.Side != "SHORT" || entry.Quantity != 2 || entry.OrderRef != "brk-split" {
		t.Errorf("post-close fill = %+v, want plain short entry", entry)
	}
	if entry.StopLoss != nil || entry.TakeProfit != nil {
		t.Errorf("post-close entry kept levels: sl=%v tp=%v", entry.StopLoss, entry.TakeProfit)
	}
}

func TestAdapter_UpdateLevelsByOrderRef(t *testing.T) {
	srv := newTestTrackerServer(t)
	srv.entryPrefix = "ent"
	a := startAdapter(t, srv, tracker.Config{Mode: "live", TrackerKey: "live:levels"})

	if err := a.UpdateLevels("missing", nil, nil); !errors.Is(err, tracker.ErrUnknownOrderRef) {
		t.Fatalf("UpdateLevels missing = %v, want ErrUnknownOrderRef", err)
	}

	a.OnFill(order.Fill{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100,
		Time:     time.Date(2024, 5, 1, 15, 0, 0, 0, time.UTC),
		OrderRef: "ord-1", ExternalID: "lvl-1",
	})
	srv.waitFor(t, http.MethodPost, "/entries")

	// The entry id is captured asynchronously from CreateEntry's response.
	deadline := time.Now().Add(2 * time.Second)
	var entryID string
	for time.Now().Before(deadline) {
		if id, ok := a.EntryID("ord-1"); ok {
			entryID = id
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if entryID != "ent-1" {
		t.Fatalf("EntryID(ord-1) = %q, want ent-1", entryID)
	}

	if err := a.UpdateLevels("ord-1", ptr(95), ptr(110)); err != nil {
		t.Fatalf("UpdateLevels: %v", err)
	}
	patch := srv.waitFor(t, http.MethodPatch, "/api/v1/entries/ent-1")
	var lv sdk.UpdateLevelsRequest
	decodeInto(t, patch, &lv)
	wantPtr(t, "stop_loss", lv.StopLoss, 95)
	wantPtr(t, "take_profit", lv.TakeProfit, 110)

	// A nil level encodes as JSON null (clears that level).
	if err := a.UpdateLevels("ord-1", nil, ptr(120)); err != nil {
		t.Fatalf("UpdateLevels clear SL: %v", err)
	}
	patch = srv.waitFor(t, http.MethodPatch, "/api/v1/entries/ent-1")
	var raw map[string]json.RawMessage
	decodeInto(t, patch, &raw)
	if string(raw["stop_loss"]) != "null" {
		t.Errorf("stop_loss = %s, want null", raw["stop_loss"])
	}
	if string(raw["take_profit"]) != "120" {
		t.Errorf("take_profit = %s, want 120", raw["take_profit"])
	}

	// Unknown refs make no request.
	before := srv.requestCount()
	if err := a.UpdateLevels("nope", ptr(1), ptr(2)); !errors.Is(err, tracker.ErrUnknownOrderRef) {
		t.Fatalf("UpdateLevels unknown = %v, want ErrUnknownOrderRef", err)
	}
	if after := srv.requestCount(); after != before {
		t.Errorf("unknown UpdateLevels made %d requests, want 0", after-before)
	}
}

func TestAdapter_UpdateLevelsPartialAndSeededEntries(t *testing.T) {
	t.Run("partial entries", func(t *testing.T) {
		srv := newTestTrackerServer(t)
		srv.entryPrefix = "ent"
		a := startAdapter(t, srv, tracker.Config{Mode: "live", TrackerKey: "live:multi"})

		t0 := time.Date(2024, 5, 2, 15, 0, 0, 0, time.UTC)
		a.OnFill(order.Fill{
			Symbol: "AAPL", Side: order.Buy, Quantity: 4, Price: 100,
			Time: t0, OrderRef: "ord-multi", ExternalID: "m-1",
		})
		srv.waitFor(t, http.MethodPost, "/entries")
		a.OnFill(order.Fill{
			Symbol: "AAPL", Side: order.Buy, Quantity: 6, Price: 101,
			Time: t0.Add(time.Minute), OrderRef: "ord-multi", ExternalID: "m-2",
		})
		srv.waitFor(t, http.MethodPost, "/entries")

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if len(a.EntryIDs("ord-multi")) == 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if got := strings.Join(a.EntryIDs("ord-multi"), ","); got != "ent-1,ent-2" {
			t.Fatalf("EntryIDs(ord-multi) = %q, want ent-1,ent-2", got)
		}
		// EntryID stays the first (oldest) id.
		if id, ok := a.EntryID("ord-multi"); !ok || id != "ent-1" {
			t.Errorf("EntryID(ord-multi) = %q, %v, want ent-1", id, ok)
		}

		if err := a.UpdateLevels("ord-multi", ptr(90), ptr(130)); err != nil {
			t.Fatalf("UpdateLevels: %v", err)
		}
		for _, wantID := range []string{"ent-1", "ent-2"} {
			patch := srv.waitFor(t, http.MethodPatch, "/api/v1/entries/"+wantID)
			var lv sdk.UpdateLevelsRequest
			decodeInto(t, patch, &lv)
			wantPtr(t, wantID+" stop_loss", lv.StopLoss, 90)
			wantPtr(t, wantID+" take_profit", lv.TakeProfit, 130)
		}
	})

	t.Run("seeded entries", func(t *testing.T) {
		srv := newTestTrackerServer(t)
		srv.seeded = []sdk.Entry{
			{ID: "seeded-1", Symbol: "AAPL", Side: "LONG", Quantity: 10, RemainingQuantity: 10, OrderRef: "seed-ord"},
			{ID: "seeded-2", Symbol: "AAPL", Side: "LONG", Quantity: 5, RemainingQuantity: 5, OrderRef: "seed-ord"},
		}
		a := startAdapter(t, srv, tracker.Config{Mode: "live", TrackerKey: "live:seeded-levels"})

		if got := strings.Join(a.EntryIDs("seed-ord"), ","); got != "seeded-1,seeded-2" {
			t.Fatalf("seeded EntryIDs(seed-ord) = %q, want seeded-1,seeded-2", got)
		}
		if id, ok := a.EntryID("seed-ord"); !ok || id != "seeded-1" {
			t.Errorf("EntryID(seed-ord) = %q, %v, want seeded-1", id, ok)
		}
		if err := a.UpdateLevels("seed-ord", ptr(95), nil); err != nil {
			t.Fatalf("UpdateLevels seeded: %v", err)
		}
		for _, wantID := range []string{"seeded-1", "seeded-2"} {
			patch := srv.waitFor(t, http.MethodPatch, "/api/v1/entries/"+wantID)
			var raw map[string]json.RawMessage
			decodeInto(t, patch, &raw)
			if string(raw["stop_loss"]) != "95" || string(raw["take_profit"]) != "null" {
				t.Errorf("%s body = stop_loss %s take_profit %s, want 95/null",
					wantID, raw["stop_loss"], raw["take_profit"])
			}
		}
	})
}

func TestAdapter_FillBeforeStartIsDropped(t *testing.T) {
	srv := newTestTrackerServer(t)
	log := &warningLogger{}
	a := tracker.New(tracker.Config{
		BaseURL:    srv.srv.URL,
		TrackerKey: "live:not-started",
		Mode:       "live",
		Logger:     log,
	})
	t.Cleanup(func() { _ = a.Close() })

	a.OnFill(order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 1, ExternalID: "x"})
	time.Sleep(50 * time.Millisecond)
	if got := srv.requestCount(); got != 0 {
		t.Errorf("fill before Start made %d requests, want 0", got)
	}
	if !log.contains("before start") {
		t.Errorf("warnings = %v, want a before-start warning", log.all())
	}
	if err := a.UpdateLevels("x", nil, nil); !errors.Is(err, tracker.ErrNotStarted) {
		t.Errorf("UpdateLevels before Start = %v, want ErrNotStarted", err)
	}
}

type warningLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *warningLogger) Info(string, ...any) {}
func (l *warningLogger) Warn(msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, msg)
}
func (l *warningLogger) Error(msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, msg)
}
func (l *warningLogger) contains(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}
func (l *warningLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.msgs...)
}

func TestAdapter_NewFromEnvEnabled(t *testing.T) {
	srv := newTestTrackerServer(t)
	t.Setenv("TRACKER_URL", srv.srv.URL+"/")
	t.Setenv("TRACKER_KEY", "env-key")
	t.Setenv("TRACKER_TIMEOUT", "2s")

	a := tracker.NewFromEnv()
	t.Cleanup(func() { _ = a.Close() })
	if !a.Enabled() {
		t.Fatal("NewFromEnv with TRACKER_URL set should be enabled")
	}
	a.WithRunInfo(tracker.RunInfo{Mode: "live", StrategyName: "env-strategy"})
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	put := srv.nextRequest(t)
	if put.Method != http.MethodPut || put.Path != "/api/v1/trackers/live:env-strategy" {
		t.Errorf("upsert request = %s %s, want PUT /api/v1/trackers/live:env-strategy", put.Method, put.Path)
	}
	if got := put.Header.Get("X-API-Key"); got != "env-key" {
		t.Errorf("X-API-Key = %q, want env-key", got)
	}
	var body sdk.TrackerUpsertRequest
	decodeInto(t, put, &body)
	if body.Mode != "live" || body.Name != "env-strategy" {
		t.Errorf("mode/name = %q/%q", body.Mode, body.Name)
	}
}

func TestAdapter_KeyDerivationAndModeDefaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  tracker.Config
		want string
	}{
		{
			name: "backtest derived key",
			cfg:  tracker.Config{Mode: "backtest", StrategyName: "momentum", RunID: "run-9"},
			want: "/api/v1/trackers/backtest:run-run-9",
		},
		{
			name: "live derived key with account",
			cfg:  tracker.Config{Mode: "live", StrategyName: "momentum", BrokerAccount: "DU1"},
			want: "/api/v1/trackers/live:DU1:momentum",
		},
		{
			name: "live derived key without account",
			cfg:  tracker.Config{Mode: "live", StrategyName: "momentum"},
			want: "/api/v1/trackers/live:momentum",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestTrackerServer(t)
			cfg := tc.cfg
			cfg.BaseURL = srv.srv.URL
			a := tracker.New(cfg)
			t.Cleanup(func() { _ = a.Close() })
			if err := a.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			put := srv.nextRequest(t)
			if put.Method != http.MethodPut || put.Path != tc.want {
				t.Errorf("upsert path = %s %s, want PUT %s", put.Method, put.Path, tc.want)
			}
			var body sdk.TrackerUpsertRequest
			decodeInto(t, put, &body)
			if body.RunID == nil || *body.RunID == "" {
				t.Errorf("run_id = %v, want generated non-empty run id", body.RunID)
			}
			if body.Mode != cfg.Mode || body.Name == "" {
				t.Errorf("mode/name = %q/%q", body.Mode, body.Name)
			}
		})
	}
}
