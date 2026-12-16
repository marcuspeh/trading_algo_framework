package execution_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/order"
)

// The broker's wire format is the ibkr-proxy SDK's, so the framework
// cannot drift from the service it talks to. This test pins the JSON
// the framework produces so a change to the SDK shows up here.
func TestBrokerRequest_WireFormat(t *testing.T) {
	req := execution.BracketOrderRequest{
		OrderRequest: execution.OrderRequest{
			Contract:      execution.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
			OutsideRth:    true,
		},
		LmtPrice:  186,
		TPPrice:   190,
		SLPrice:   180,
		ParentTIF: "GTC",
	}

	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"symbol":        "AAPL",
		"action":        "BUY",
		"totalQuantity": float64(10),
		"outsideRth":    true,
		"lmtPrice":      float64(186),
		"tpPrice":       float64(190),
		"slPrice":       float64(180),
		"parentTif":     "GTC",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s=%v want %v", k, got[k], v)
		}
	}
}

// The live executor must send the whole number of shares the broker
// expects, and refuse a fractional one rather than truncating it.
func TestLiveExecutor_RejectsFractionalQuantity(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)
	_, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10.5, Type: order.Market,
	})
	if err == nil {
		t.Fatal("expected an error for a fractional quantity")
	}
	if len(b.orders) != 0 {
		t.Fatalf("the broker was called with %d orders", len(b.orders))
	}
}

// A limit order with protective legs is sent as a bracket, with the
// order's time in force carried on the parent.
func TestLiveExecutor_BracketOrder(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	limit, tp, sl := 186.0, 190.0, 180.0
	res, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
		Limit: &limit, TakeProfit: &tp, StopLoss: &sl,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.bracketOrders) != 1 {
		t.Fatalf("expected one bracket order, got %d", len(b.bracketOrders))
	}
	got := b.bracketOrders[0]
	if got.ParentTIF != "GTC" {
		t.Errorf("ParentTIF=%q want GTC", got.ParentTIF)
	}
	if got.LmtPrice != limit || got.TPPrice != tp || got.SLPrice != sl {
		t.Errorf("prices=%+v", got)
	}
	if got.Contract.Symbol != "AAPL" {
		t.Errorf("symbol=%q", got.Contract.Symbol)
	}
	if res.ID != "201" {
		t.Errorf("id=%q want the parent order id", res.ID)
	}
}

// An order with protective legs but no limit price cannot be a
// bracket, and must be rejected rather than silently degraded.
func TestLiveExecutor_BracketWithoutLimitIsRejected(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	tp, sl := 190.0, 180.0
	_, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
		TakeProfit: &tp, StopLoss: &sl,
	})
	if err == nil {
		t.Fatal("expected an error for a bracket without a limit price")
	}
	if len(b.orders) != 0 || len(b.bracketOrders) != 0 {
		t.Fatal("the order was sent to the broker anyway")
	}
}

// The executor refuses a bracket whose legs are non-positive or on the
// wrong side of its entry price, rather than sending it to the broker.
func TestLiveExecutor_RejectsInvalidProtectiveLegs(t *testing.T) {
	limit, tp, sl := 186.0, 190.0, 180.0
	zero, neg, above, below := 0.0, -5.0, 200.0, 170.0

	cases := []struct {
		name  string
		order order.Order
	}{
		{
			name: "zero take-profit",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &zero, StopLoss: &sl},
		},
		{
			name: "negative stop-loss",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &tp, StopLoss: &neg},
		},
		{
			name: "buy take-profit below the limit",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &below, StopLoss: &sl},
		},
		{
			name: "buy stop-loss above the limit",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &tp, StopLoss: &above},
		},
		{
			name: "sell take-profit above the limit",
			order: order.Order{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &above, StopLoss: &above},
		},
		{
			name: "sell stop-loss below the limit",
			order: order.Order{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &below, StopLoss: &below},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBroker{}
			exec := execution.NewBroker(b)
			if _, err := exec.Submit(context.Background(), tc.order); err == nil {
				t.Fatal("expected an error for invalid protective legs")
			}
			if len(b.bracketOrders) != 0 {
				t.Fatalf("the broker was called with %d bracket orders", len(b.bracketOrders))
			}
		})
	}
}

// A sell bracket is valid when its take-profit is below the entry and
// its stop-loss above it.
func TestLiveExecutor_SellBracketOrder(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	limit, tp, sl := 186.0, 180.0, 190.0
	if _, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Limit,
		Limit: &limit, TakeProfit: &tp, StopLoss: &sl,
	}); err != nil {
		t.Fatal(err)
	}
	if len(b.bracketOrders) != 1 {
		t.Fatalf("expected one bracket order, got %d", len(b.bracketOrders))
	}
}

// An order with only one protective leg cannot be sent to the broker,
// which places a bracket or nothing, so it is rejected rather than
// trading without the protection it asked for.
func TestLiveExecutor_LoneProtectiveLegIsRejected(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	limit, sl := 186.0, 180.0
	_, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
		Limit: &limit, StopLoss: &sl,
	})
	if err == nil {
		t.Fatal("expected an error for an order with a lone protective leg")
	}
	if len(b.orders) != 0 || len(b.limitOrders) != 0 || len(b.bracketOrders) != 0 {
		t.Fatal("the order was sent to the broker anyway")
	}
}

// A limit order defaults to GTC so that it rests across sessions, the
// same as the backtest.
func TestLiveExecutor_LimitOrderDefaultsToGTC(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	limit := 100.0
	if _, err := exec.Submit(context.Background(), order.Order{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit, Limit: &limit,
	}); err != nil {
		t.Fatal(err)
	}
	if len(b.limitOrders) != 1 {
		t.Fatalf("expected one limit order, got %d", len(b.limitOrders))
	}
	if b.limitOrders[0].TIF != "GTC" {
		t.Errorf("TIF=%q want GTC", b.limitOrders[0].TIF)
	}
}

// A strategy that gives its orders ids gets real idempotency: the same
// order submitted twice carries the same key, so the broker returns the
// first response rather than placing it twice.
func TestLiveExecutor_SameOrderCarriesTheSameIdempotencyKey(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	o := order.Order{
		ID: "signal-42", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
	}
	for i := 0; i < 2; i++ {
		if _, err := exec.Submit(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.keys) != 2 {
		t.Fatalf("expected 2 keys, got %d", len(b.keys))
	}
	if b.keys[0] != b.keys[1] {
		t.Error("the two submissions of the same order carried different keys")
	}
	if b.keys[0] == "" {
		t.Error("an idempotency key was empty")
	}
}

// The broker's idempotency cache is shared across the market, limit and
// bracket endpoints, so the same id used for two different order types
// must not carry the same key.
func TestLiveExecutor_DifferentOrderTypesCarryDifferentKeys(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	limit := 100.0
	market := order.Order{
		ID: "signal-42", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
	}
	limitOrder := order.Order{
		ID: "signal-42", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit, Limit: &limit,
	}
	if _, err := exec.Submit(context.Background(), market); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Submit(context.Background(), limitOrder); err != nil {
		t.Fatal(err)
	}
	if b.keys[0] == b.keys[1] {
		t.Error("a market order and a limit order shared an idempotency key")
	}
}

// The same id used for different orders must not carry the same key:
// the broker's idempotency cache would otherwise answer the second
// order with the first order's response instead of placing it.
func TestLiveExecutor_DifferentOrdersWithTheSameIDCarryDifferentKeys(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	first := order.Order{ID: "signal-42", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market}
	second := order.Order{ID: "signal-42", Symbol: "AAPL", Side: order.Buy, Quantity: 20, Type: order.Market}
	third := order.Order{ID: "signal-42", Symbol: "MSFT", Side: order.Buy, Quantity: 10, Type: order.Market}
	for _, o := range []order.Order{first, second, third} {
		if _, err := exec.Submit(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.keys) != 3 {
		t.Fatalf("expected 3 keys, got %d", len(b.keys))
	}
	if b.keys[0] == b.keys[1] || b.keys[0] == b.keys[2] || b.keys[1] == b.keys[2] {
		t.Errorf("orders with the same id but different terms shared an idempotency key: %v", b.keys)
	}
}

// An order with no id cannot be recognised as a repeat, so it gets a
// fresh key each time.
func TestLiveExecutor_OrderWithoutAnIDCarriesAFreshKey(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	o := order.Order{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
	}
	for i := 0; i < 2; i++ {
		if _, err := exec.Submit(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if b.keys[0] == b.keys[1] {
		t.Error("the two submissions shared an idempotency key")
	}
}

// The strategy's own id travels as the broker's order reference, so a
// human can reconcile the broker's orders with the strategy's.
func TestLiveExecutor_OrderRefCarriesTheStrategyID(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	if _, err := exec.Submit(context.Background(), order.Order{
		ID: "signal-42", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
	}); err != nil {
		t.Fatal(err)
	}
	if b.orders[0].OrderRef != "signal-42" {
		t.Errorf("OrderRef=%q want signal-42", b.orders[0].OrderRef)
	}
}

// A resting order's limit price can be changed, and an unknown order
// id is an error rather than a silent no-op.
func TestLiveExecutor_UpdateOrder(t *testing.T) {
	b := &fakeBroker{}
	exec := execution.NewBroker(b)

	if err := exec.Update(context.Background(), "42", 99.5); err != nil {
		t.Fatal(err)
	}
	if len(b.updates) != 1 {
		t.Fatalf("expected one update, got %d", len(b.updates))
	}
	if b.updates[0].LmtPrice == nil || *b.updates[0].LmtPrice != 99.5 {
		t.Errorf("limit=%v want 99.5", b.updates[0].LmtPrice)
	}

	if err := exec.Update(context.Background(), "not-a-number", 99.5); err == nil {
		t.Error("expected an error for an invalid order id")
	}
	if err := exec.Update(context.Background(), "42", 0); err == nil {
		t.Error("expected an error for a non-positive price")
	}
}
