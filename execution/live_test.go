package execution_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
)

type fakeBroker struct {
	mu            sync.Mutex
	orders        []execution.MarketOrderRequest
	limitOrders   []execution.LimitOrderRequest
	bracketOrders []execution.BracketOrderRequest
	updates       []execution.UpdateOrderRequest
	positions     []execution.PositionResponse
	openOrders    []execution.OpenOrderResponse
	nav           float64
	failNext      bool
	cancels       []int
	keys          []string
}

func (f *fakeBroker) Health(_ context.Context) (*execution.HealthResponse, error) {
	return &execution.HealthResponse{Status: "ok", IBKRConnected: true}, nil
}

func (f *fakeBroker) PlaceMarketOrder(_ context.Context, req execution.MarketOrderRequest, key string) (*execution.OrderResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return nil, errors.New("broker down")
	}
	f.orders = append(f.orders, req)
	f.keys = append(f.keys, key)
	return &execution.OrderResponse{OrderId: len(f.orders), PermId: 5000 + len(f.orders)}, nil
}

func (f *fakeBroker) PlaceLimitOrder(_ context.Context, req execution.LimitOrderRequest, key string) (*execution.OrderResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limitOrders = append(f.limitOrders, req)
	f.keys = append(f.keys, key)
	return &execution.OrderResponse{OrderId: 100 + len(f.limitOrders), PermId: 6000 + len(f.limitOrders)}, nil
}

func (f *fakeBroker) PlaceBracketOrder(_ context.Context, req execution.BracketOrderRequest, key string) (*execution.BracketOrderResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bracketOrders = append(f.bracketOrders, req)
	f.keys = append(f.keys, key)
	return &execution.BracketOrderResponse{
		ParentOrderId: 200 + len(f.bracketOrders),
		ParentPermId:  7000 + len(f.bracketOrders),
	}, nil
}

func (f *fakeBroker) UpdateOrder(_ context.Context, id int, req execution.UpdateOrderRequest) (*execution.OrderResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, req)
	return &execution.OrderResponse{OrderId: id}, nil
}

func (f *fakeBroker) CancelOrder(_ context.Context, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, id)
	return nil
}

func (f *fakeBroker) GetPositions(_ context.Context) ([]execution.PositionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]execution.PositionResponse, len(f.positions))
	copy(out, f.positions)
	return out, nil
}

func (f *fakeBroker) GetOpenOrders(_ context.Context) ([]execution.OpenOrderResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]execution.OpenOrderResponse, len(f.openOrders))
	copy(out, f.openOrders)
	return out, nil
}

func (f *fakeBroker) GetAccountNAV(_ context.Context) (*execution.AccountNAVResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &execution.AccountNAVResponse{Account: "X", NAV: f.nav}, nil
}

func TestLiveExecutor_SubmitMarket(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)
	res, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ID != "1" {
		t.Fatalf("ID=%s", res.ID)
	}
	if b.orders[0].Action != "BUY" {
		t.Fatalf("action=%s", b.orders[0].Action)
	}
}

func TestLiveExecutor_SubmitLimit(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)
	limit := 99.0
	_, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Sell, Quantity: 5, Type: order.Limit, Limit: &limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.limitOrders[0].LmtPrice != 99 {
		t.Fatalf("price=%f", b.limitOrders[0].LmtPrice)
	}
}

func TestLiveExecutor_Cancel(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)
	if err := exec.Cancel(context.Background(), "42"); err != nil {
		t.Fatal(err)
	}
	if b.cancels[0] != 42 {
		t.Fatalf("cancels=%v", b.cancels)
	}
	if err := exec.Cancel(context.Background(), "not-a-number"); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestReconciler_OverwritesMirrorWithBrokerTruth(t *testing.T) {
	b := &fakeBroker{
		positions: []execution.PositionResponse{
			{ConId: 1, Symbol: "AAPL", Quantity: 10, AverageCost: 100},
			{ConId: 2, Symbol: "MSFT", Quantity: -3, AverageCost: 250},
		},
		nav: 5000,
	}
	mirror := portfolio.NewLive()
	r := execution.NewReconciler(b, mirror, nil)
	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Positions != 2 || !res.HasNAV || res.NAV != 5000 {
		t.Fatalf("res=%+v", res)
	}
	if got := mirror.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("AAPL=%f", got)
	}
}

// fixedPrices answers with one fixed bar, so a test can say which
// session's price the reconciler is handed.
type fixedPrices struct {
	bar order.Bar
}

func (p fixedPrices) BarsBatch(_ context.Context, symbols []string, _ int, _ time.Time) (map[string][]order.Bar, error) {
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		bar := p.bar
		bar.Symbol = symbol
		out[symbol] = []order.Bar{bar}
	}
	return out, nil
}

// sessionAt returns a session whose clock reads the given time, so the
// reconciler anchors on a session the test chose.
func sessionAt(now time.Time) *clock.Session {
	clk := clock.NewBacktest(now)
	clk.Set(now)
	return clock.NewSession(clk, published.New())
}

// onePositionBroker is a broker holding a single long position.
func onePositionBroker(nav float64) *fakeBroker {
	return &fakeBroker{
		positions: []execution.PositionResponse{
			{ConId: 1, Symbol: "AAPL", Quantity: 10, AverageCost: 100},
		},
		nav: nav,
	}
}

// The session's own bar marks the position, so the cash is derived.
func TestReconciler_DerivesCashFromTheSessionsOwnMark(t *testing.T) {
	// 17:00 ET on a Wednesday: the session has closed, so the anchor is
	// that Wednesday.
	now := time.Date(2024, 1, 10, 17, 0, 0, 0, clock.NYSE)
	b := onePositionBroker(5000)
	mirror := portfolio.NewLive()
	r := execution.NewReconciler(b, mirror, nil).WithPrices(
		fixedPrices{bar: order.Bar{Symbol: "AAPL", Timestamp: time.Date(2024, 1, 10, 0, 0, 0, 0, clock.NYSE), Close: 100}},
		sessionAt(now),
	)

	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasCash {
		t.Fatal("the cash was not derived from the session's own bar")
	}
	if res.Cash != 4000 {
		t.Errorf("cash=%f want 4000 (5000 NAV less 10 x 100)", res.Cash)
	}
}

// A mark from an earlier session leaves the cash unknown.
//
// When the service has not published the session's bar yet, the newest
// bar it has is an earlier session's. Valuing the position at it would
// make the derived cash quietly wrong, and a strategy sizing off that
// cash would mis-size its orders - so the cash is reported unknown
// instead.
func TestReconciler_LeavesCashUnknownWhenTheMarkIsStale(t *testing.T) {
	now := time.Date(2024, 1, 10, 17, 0, 0, 0, clock.NYSE)
	b := onePositionBroker(5000)
	mirror := portfolio.NewLive()
	r := execution.NewReconciler(b, mirror, nil).WithPrices(
		// The previous session's bar: a price, but not this session's.
		fixedPrices{bar: order.Bar{Symbol: "AAPL", Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, clock.NYSE), Close: 100}},
		sessionAt(now),
	)

	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.HasCash {
		t.Errorf("the cash was derived from a stale mark: %f", res.Cash)
	}
	if mirror.CashKnown() {
		t.Error("the mirror reports a cash it cannot know")
	}
	// The positions still come from the broker: a stale mark affects
	// the derived cash, not the broker's truth.
	if got := mirror.Position("AAPL").Quantity; got != 10 {
		t.Errorf("AAPL=%f want 10", got)
	}
}

// batchPrices answers with a bar per symbol and records the calls it
// was asked for.
type batchPrices struct {
	mu    sync.Mutex
	calls [][]string
	bars  map[string]order.Bar
}

func (p *batchPrices) BarsBatch(_ context.Context, symbols []string, _ int, _ time.Time) (map[string][]order.Bar, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, append([]string(nil), symbols...))
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		bar, ok := p.bars[symbol]
		if !ok {
			continue
		}
		out[symbol] = []order.Bar{bar}
	}
	return out, nil
}

// The marks for the positions are asked for in one batch, not one
// request per position.
func TestReconciler_AsksForTheMarksInOneBatch(t *testing.T) {
	now := time.Date(2024, 1, 10, 17, 0, 0, 0, clock.NYSE)
	b := &fakeBroker{
		positions: []execution.PositionResponse{
			{ConId: 1, Symbol: "AAPL", Quantity: 10, AverageCost: 100},
			{ConId: 2, Symbol: "MSFT", Quantity: 5, AverageCost: 200},
		},
		nav: 5000,
	}
	day := time.Date(2024, 1, 10, 0, 0, 0, 0, clock.NYSE)
	prices := &batchPrices{bars: map[string]order.Bar{
		"AAPL": {Symbol: "AAPL", Timestamp: day, Close: 100},
		"MSFT": {Symbol: "MSFT", Timestamp: day, Close: 200},
	}}
	mirror := portfolio.NewLive()
	r := execution.NewReconciler(b, mirror, nil).WithPrices(prices, sessionAt(now))

	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasCash {
		t.Fatal("the cash was not derived")
	}
	if res.Cash != 3000 {
		t.Errorf("cash=%f want 3000 (5000 NAV less 10 x 100 and 5 x 200)", res.Cash)
	}
	if len(prices.calls) != 1 {
		t.Fatalf("the marks were asked for %d times, want 1", len(prices.calls))
	}
	if got := len(prices.calls[0]); got != 2 {
		t.Errorf("the batch carried %d symbols, want 2", got)
	}
}

// The broker values the account live, so between the open and the
// close the NAV carries the session's intraday P&L while the marks are
// the previous session's close. The difference would land in the cash,
// so the cash is reported unknown instead.
func TestReconciler_LeavesCashUnknownWhenTheAccountIsValuedIntraday(t *testing.T) {
	// 10:00 ET on a Wednesday: the session is open.
	now := time.Date(2024, 1, 10, 10, 0, 0, 0, clock.NYSE)
	b := onePositionBroker(5000)
	mirror := portfolio.NewLive()
	r := execution.NewReconciler(b, mirror, nil).WithPrices(
		fixedPrices{bar: order.Bar{Symbol: "AAPL", Timestamp: time.Date(2024, 1, 10, 0, 0, 0, 0, clock.NYSE), Close: 100}},
		sessionAt(now),
	)

	res, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.HasCash {
		t.Errorf("the cash was derived from an intraday NAV: %f", res.Cash)
	}
	if mirror.CashKnown() {
		t.Error("the mirror reports a cash it cannot know")
	}
}
