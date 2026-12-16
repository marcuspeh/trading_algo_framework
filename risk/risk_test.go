package risk_test

import (
	"errors"
	"testing"

	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/risk"
)

func TestBasic_KeepsValidOrders(t *testing.T) {
	m := risk.NewBasic()
	orders := []order.Order{
		{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market},
	}
	kept, err := m.Validate(nil, orders)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(kept) != 1 {
		t.Fatalf("kept=%d want 1", len(kept))
	}
}

func TestBasic_RejectsMalformedOrders(t *testing.T) {
	m := risk.NewBasic()
	limit := 0.0
	orders := []order.Order{
		{Symbol: "", Quantity: 10, Type: order.Market},
		{Symbol: "AAPL", Quantity: 0, Type: order.Market},
		{Symbol: "AAPL", Quantity: 10, Type: order.OrderType(99)},
		{Symbol: "AAPL", Quantity: 10, Type: order.Limit, Limit: &limit},
	}
	kept, err := m.Validate(nil, orders)
	if len(kept) != 0 {
		t.Fatalf("kept=%d want 0", len(kept))
	}
	reasons := risk.Rejected(err)
	if len(reasons) != 4 {
		t.Fatalf("reasons=%d want 4", len(reasons))
	}
}

// TestBasic_PartialRejectionKeepsGoodOrders verifies that one bad order
// does not discard the good ones.
func TestBasic_PartialRejectionKeepsGoodOrders(t *testing.T) {
	m := risk.NewBasic()
	orders := []order.Order{
		{Symbol: "AAPL", Quantity: 10, Type: order.Market},
		{Symbol: "", Quantity: 10, Type: order.Market},
		{Symbol: "MSFT", Quantity: 5, Type: order.Market},
	}
	kept, err := m.Validate(nil, orders)
	if len(kept) != 2 {
		t.Fatalf("kept=%d want 2", len(kept))
	}
	reasons := risk.Rejected(err)
	if len(reasons) != 1 {
		t.Fatalf("reasons=%d want 1", len(reasons))
	}
}

func TestRejected_NonReasonsErrorReturnsNil(t *testing.T) {
	if got := risk.Rejected(errors.New("boom")); got != nil {
		t.Fatalf("reasons=%v want nil", got)
	}
	if got := risk.Rejected(nil); got != nil {
		t.Fatalf("reasons=%v want nil", got)
	}
}

func TestReasons_ErrorMessage(t *testing.T) {
	rs := risk.Reasons{{Order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10}, Reason: "empty symbol"}}
	if got := rs.Error(); got == "" {
		t.Fatal("expected a message")
	}
}

// An order with protective legs but no entry price cannot be a
// bracket, so it is rejected rather than sent as a plain order.
func TestBasic_ProtectiveLegsRequireALimitPrice(t *testing.T) {
	tp, sl := 190.0, 180.0
	limit := 186.0

	cases := []struct {
		name  string
		order order.Order
		ok    bool
	}{
		{
			name:  "market order with legs",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market, TakeProfit: &tp, StopLoss: &sl},
			ok:    false,
		},
		{
			name:  "limit order with legs and a price",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit, Limit: &limit, TakeProfit: &tp, StopLoss: &sl},
			ok:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, err := risk.NewBasic().Validate(nil, []order.Order{tc.order})
			if tc.ok {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(kept) != 1 {
					t.Fatalf("kept=%d want 1", len(kept))
				}
				return
			}
			if len(risk.Rejected(err)) != 1 {
				t.Fatalf("expected one rejection, got %v", err)
			}
		})
	}
}

// A lone protective leg cannot be sent to the broker, which places a
// bracket or nothing, so the order is rejected rather than trading
// without the protection it asked for.
func TestBasic_ProtectiveOrderNeedsBothLegs(t *testing.T) {
	tp, sl := 190.0, 180.0
	limit := 186.0

	cases := []struct {
		name  string
		order order.Order
	}{
		{
			name:  "take-profit only",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit, Limit: &limit, TakeProfit: &tp},
		},
		{
			name:  "stop-loss only",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit, Limit: &limit, StopLoss: &sl},
		},
		{
			name:  "take-profit only on a market order",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market, TakeProfit: &tp},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, err := risk.NewBasic().Validate(nil, []order.Order{tc.order})
			if len(kept) != 0 {
				t.Fatalf("kept=%d want 0", len(kept))
			}
			if len(risk.Rejected(err)) != 1 {
				t.Fatalf("expected one rejection, got %v", err)
			}
		})
	}
}

// A bracket's protective legs have to be real prices on the right side
// of the entry: a stop above the entry can never protect a long, and a
// non-positive leg would be dropped on the way to the broker.
func TestBasic_ProtectiveLegsMustBracketTheLimitPrice(t *testing.T) {
	limit := 186.0
	tp := 190.0
	sl := 180.0
	badTP := 180.0
	badSL := 200.0
	zero := 0.0
	neg := -5.0

	cases := []struct {
		name  string
		order order.Order
		ok    bool
	}{
		{
			name: "buy bracket with legs on the right sides",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &tp, StopLoss: &sl},
			ok: true,
		},
		{
			name: "sell bracket with legs on the right sides",
			order: order.Order{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &sl, StopLoss: &tp},
			ok: true,
		},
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
				Limit: &limit, TakeProfit: &badTP, StopLoss: &badTP},
		},
		{
			name: "buy stop-loss above the limit",
			order: order.Order{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &badSL, StopLoss: &badSL},
		},
		{
			name: "sell take-profit above the limit",
			order: order.Order{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &badSL, StopLoss: &badSL},
		},
		{
			name: "sell stop-loss below the limit",
			order: order.Order{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Limit,
				Limit: &limit, TakeProfit: &badTP, StopLoss: &badTP},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, err := risk.NewBasic().Validate(nil, []order.Order{tc.order})
			if tc.ok {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(kept) != 1 {
					t.Fatalf("kept=%d want 1", len(kept))
				}
				return
			}
			if len(kept) != 0 {
				t.Fatalf("kept=%d want 0", len(kept))
			}
			if len(risk.Rejected(err)) != 1 {
				t.Fatalf("expected one rejection, got %v", err)
			}
		})
	}
}

// The broker takes whole shares, so a fractional quantity is rejected
// here rather than refused later at submission.
func TestBasic_RejectsFractionalQuantity(t *testing.T) {
	kept, err := risk.NewBasic().Validate(nil, []order.Order{
		{Symbol: "AAPL", Side: order.Buy, Quantity: 10.5, Type: order.Market},
	})
	if len(kept) != 0 {
		t.Fatalf("kept=%d want 0", len(kept))
	}
	if len(risk.Rejected(err)) != 1 {
		t.Fatalf("expected one rejection, got %v", err)
	}
}
