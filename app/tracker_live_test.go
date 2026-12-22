package app

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/marcuspeh/trading-framework/broker"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/config"
	"github.com/marcuspeh/trading-framework/fills"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/logging"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/tracker"
)

type liveTrackerRequest struct {
	Method   string
	Path     string
	RawQuery string
	Body     []byte
}

type liveTrackerServer struct {
	srv    *httptest.Server
	events chan liveTrackerRequest
}

func newLiveTrackerServer(t *testing.T) *liveTrackerServer {
	t.Helper()
	s := &liveTrackerServer{events: make(chan liveTrackerRequest, 64)}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.events <- liveTrackerRequest{
			Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Body: body,
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/trackers/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/v1/trackers/")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "tracker-1", "key": key, "mode": "live"})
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

func (s *liveTrackerServer) next(t *testing.T) liveTrackerRequest {
	t.Helper()
	select {
	case r := <-s.events:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tracker request")
		return liveTrackerRequest{}
	}
}

type trackerLiveBroker struct {
	mu     sync.Mutex
	nav    float64
	placed chan broker.MarketOrderRequest
}

func newTrackerLiveBroker() *trackerLiveBroker {
	return &trackerLiveBroker{nav: 100_000, placed: make(chan broker.MarketOrderRequest, 4)}
}

func (b *trackerLiveBroker) Health(context.Context) (*broker.HealthResponse, error) {
	return &broker.HealthResponse{Status: "ok", IBKRConnected: true}, nil
}

func (b *trackerLiveBroker) PlaceMarketOrder(_ context.Context, req broker.MarketOrderRequest, _ string) (*broker.OrderResponse, error) {
	b.placed <- req
	return &broker.OrderResponse{OrderId: 7, PermId: 7}, nil
}

func (b *trackerLiveBroker) PlaceLimitOrder(context.Context, broker.LimitOrderRequest, string) (*broker.OrderResponse, error) {
	return &broker.OrderResponse{OrderId: 7}, nil
}

func (b *trackerLiveBroker) PlaceBracketOrder(context.Context, broker.BracketOrderRequest, string) (*broker.BracketOrderResponse, error) {
	return &broker.BracketOrderResponse{ParentOrderId: 7}, nil
}

func (b *trackerLiveBroker) UpdateOrder(_ context.Context, id int, _ broker.UpdateOrderRequest) (*broker.OrderResponse, error) {
	return &broker.OrderResponse{OrderId: id}, nil
}

func (b *trackerLiveBroker) CancelOrder(context.Context, int) error { return nil }

func (b *trackerLiveBroker) GetPositions(context.Context) ([]broker.PositionResponse, error) {
	return nil, nil
}

func (b *trackerLiveBroker) GetOpenOrders(context.Context) ([]broker.OpenOrderResponse, error) {
	return nil, nil
}

func (b *trackerLiveBroker) GetAccountNAV(context.Context) (*broker.AccountNAVResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return &broker.AccountNAVResponse{Account: "DU777", NAV: b.nav, Currency: "USD"}, nil
}

// A live run with WithTracker upserts live metadata (including the
// broker account), receives orders through the executor's order sink,
// and fans the broker's fill webhook report out to both the tearsheet
// and the tracker adapter.
func TestApp_LiveTrackerWiring(t *testing.T) {
	srv := newLiveTrackerServer(t)
	now := time.Date(2024, 1, 10, 16, 0, 0, 0, clock.NYSE)
	clk := clock.NewBacktest(now)
	clk.Set(now)
	b := newTrackerLiveBroker()
	dir := t.TempDir()

	adapter := tracker.New(tracker.Config{
		BaseURL:    srv.srv.URL,
		TrackerKey: "live:DU777:momentum",
		Mode:       "live",
	})
	a := NewApp(
		WithCalendarProvider(published.New()),
		WithLive(LiveConfig{Broker: b, Clock: clk}),
		WithMarketClient(clients.NewStaticBars(map[string][]order.Bar{})),
		WithUniverseClient(liveFakeUniverse{}),
		WithConfigClient(config.NewMap(map[string]string{"max_positions": "3"})),
		WithTearsheetDir(dir),
		WithStrategyID("momentum"),
		WithTracker(adapter),
	)
	if err := a.RegisterJob(job.Job{
		Name: "trade", Time: job.Time(16, 0),
		Handler: func(job.Context, time.Time) ([]order.Order, error) {
			return []order.Order{{
				ID: "live-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
			}}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.RunContext(ctx) }()

	put := srv.next(t)
	if put.Method != http.MethodPut || put.Path != "/api/v1/trackers/live:DU777:momentum" {
		t.Fatalf("upsert request = %s %s", put.Method, put.Path)
	}
	var upsert sdk.TrackerUpsertRequest
	if err := json.Unmarshal(put.Body, &upsert); err != nil {
		t.Fatalf("decode upsert: %v", err)
	}
	if upsert.Mode != "live" || upsert.Name != "momentum" {
		t.Errorf("mode/name = %q/%q", upsert.Mode, upsert.Name)
	}
	if upsert.StrategyName == nil || *upsert.StrategyName != "momentum" {
		t.Errorf("strategy_name = %v", upsert.StrategyName)
	}
	if upsert.BrokerAccount == nil || *upsert.BrokerAccount != "DU777" {
		t.Errorf("broker_account = %v, want DU777", upsert.BrokerAccount)
	}
	if upsert.RunID == nil || *upsert.RunID == "" {
		t.Errorf("run_id = %v, want non-empty", upsert.RunID)
	}
	if !upsert.StartedAt.Equal(now.UTC()) {
		t.Errorf("started_at = %v, want %v", upsert.StartedAt, now.UTC())
	}
	if upsert.EndedAt != nil {
		t.Errorf("ended_at = %v, want omitted for a live run", *upsert.EndedAt)
	}
	meta, ok := upsert.Meta.(map[string]any)
	if !ok {
		t.Fatalf("meta = %#v, want object", upsert.Meta)
	}
	cfgSnap, ok := meta["config"].(map[string]any)
	if !ok || cfgSnap["max_positions"] != "3" {
		t.Errorf("meta.config = %#v", meta["config"])
	}

	seed := srv.next(t)
	if seed.Method != http.MethodGet || !strings.HasSuffix(seed.Path, "/entries") {
		t.Fatalf("seed request = %s %s", seed.Method, seed.Path)
	}

	select {
	case placed := <-b.placed:
		if placed.Contract.Symbol != "AAPL" || placed.TotalQuantity != 10 {
			t.Errorf("placed order = %+v", placed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("job did not submit its order")
	}

	// The executor records the order before the broker returns; wait
	// until the fills registry can name the fill.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, match := a.fills.Lookup(7, "live-1"); match == fills.PermIDMatch {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fills registry never recorded the order")
		}
		time.Sleep(5 * time.Millisecond)
	}

	report := `{"permId":7,"execId":"exec-live-1","fillPrice":100,"fillQty":10,"orderRef":"live-1","commission":1}`
	webhook := httptest.NewRequest(http.MethodPost, "/fills", strings.NewReader(report))
	rec := httptest.NewRecorder()
	a.fills.Handler(logging.Nop()).ServeHTTP(rec, webhook)
	if rec.Code != http.StatusOK {
		t.Fatalf("fill webhook status = %d", rec.Code)
	}

	entryReq := srv.next(t)
	if entryReq.Method != http.MethodPost || !strings.HasSuffix(entryReq.Path, "/entries") {
		t.Fatalf("fill request = %s %s, want POST entries", entryReq.Method, entryReq.Path)
	}
	var entry sdk.EntryRequest
	if err := json.Unmarshal(entryReq.Body, &entry); err != nil {
		t.Fatalf("decode entry: %v", err)
	}
	if entry.Symbol != "AAPL" || entry.Side != "LONG" || entry.Quantity != 10 || entry.Price != 100 {
		t.Errorf("entry = %+v", entry)
	}
	if entry.OrderRef != "live-1" || entry.ExternalID != "exec-live-1" || entry.Source != "live" {
		t.Errorf("entry identity = %+v", entry)
	}
	if entry.StopLoss != nil || entry.TakeProfit != nil {
		t.Errorf("plain entry carried levels: sl=%v tp=%v", entry.StopLoss, entry.TakeProfit)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("live run did not stop")
	}

	// The tearsheet sink still received the fill alongside the tracker.
	files, err := filepath.Glob(filepath.Join(dir, "*.html"))
	if err != nil || len(files) != 1 {
		t.Fatalf("tearsheets = %v (err=%v), want one file", files, err)
	}
	page, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), "AAPL") {
		t.Error("tearsheet does not carry the fanned-out live fill")
	}
}
