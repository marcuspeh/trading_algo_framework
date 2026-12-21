package execution_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/broker/mock"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
)

type orderSinkFunc func(order.Order)

func (f orderSinkFunc) OnOrder(o order.Order) { f(o) }

type fillSinkFunc func(order.Fill)

func (f fillSinkFunc) OnFill(fill order.Fill) { f(fill) }

// The live executor reports each order to its sink before the broker is
// called, with the order exactly as the strategy submitted it.
func TestLiveExecutor_OrderSinkCalledBeforeBrokerSubmission(t *testing.T) {
	b := &fakeBroker{}
	ctx := context.Background()

	var got []order.Order
	var brokerCountAtSink []int
	exec := execution.NewBroker(b).WithOrderSink(orderSinkFunc(func(o order.Order) {
		var n int
		b.mu.Lock()
		n = len(b.orders) + len(b.limitOrders) + len(b.bracketOrders)
		b.mu.Unlock()
		brokerCountAtSink = append(brokerCountAtSink, n)
		got = append(got, o)
	}))

	limit, tp, sl := 186.0, 190.0, 180.0
	orders := []order.Order{
		{ID: "mkt-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market},
		{ID: "lim-1", Symbol: "MSFT", Side: order.Sell, Quantity: 5, Type: order.Limit, Limit: &limit, TIF: "DAY"},
		{ID: "brk-1", Symbol: "NVDA", Side: order.Buy, Quantity: 3, Type: order.Limit, Limit: &limit, TakeProfit: &tp, StopLoss: &sl, OutsideRTH: true},
	}
	for _, o := range orders {
		if _, err := exec.Submit(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	if len(got) != len(orders) {
		t.Fatalf("sink received %d orders, want %d", len(got), len(orders))
	}
	for i := range orders {
		if !reflect.DeepEqual(got[i], orders[i]) {
			t.Errorf("order %d = %+v, want %+v", i, got[i], orders[i])
		}
		if brokerCountAtSink[i] != i {
			t.Errorf("order %d: broker had %d calls when the sink ran, want %d (sink must run first)",
				i, brokerCountAtSink[i], i)
		}
	}
	if len(b.orders) != 1 || len(b.limitOrders) != 1 || len(b.bracketOrders) != 1 {
		t.Fatalf("broker calls: market=%d limit=%d bracket=%d, want 1 each",
			len(b.orders), len(b.limitOrders), len(b.bracketOrders))
	}
}

// An executor configured with no order sink, or a nil one, still submits.
func TestBroker_NilOrderSinkIsSafe(t *testing.T) {
	for _, exec := range []*execution.Broker{
		execution.NewBroker(&fakeBroker{}),
		execution.NewBroker(&fakeBroker{}).WithOrderSink(nil),
	} {
		if _, err := exec.Submit(context.Background(), order.Order{
			Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// An order that fails validation never reaches the broker, so the sink
// is not told about it.
func TestBroker_OrderSinkNotCalledForRejectedOrder(t *testing.T) {
	calls := 0
	exec := execution.NewBroker(&fakeBroker{}).WithOrderSink(orderSinkFunc(func(order.Order) {
		calls++
	}))

	limit, tp, sl := 100.0, 90.0, 110.0
	rejected := []order.Order{
		{Side: order.Buy, Quantity: 10, Type: order.Market},
		{Symbol: "AAPL", Side: order.Buy, Quantity: 10.5, Type: order.Market},
		{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Limit,
			Limit: &limit, TakeProfit: &tp, StopLoss: &sl},
	}
	for _, o := range rejected {
		if _, err := exec.Submit(context.Background(), o); err == nil {
			t.Fatalf("order %+v was accepted, want an error", o)
		}
	}
	if calls != 0 {
		t.Errorf("sink received %d orders, want 0", calls)
	}
}

// In a backtest the mock broker books the fill during PlaceMarketOrder.
// The order sink still runs first, so the fill cannot race the order
// intent.
func TestBacktestMock_OrderSinkCalledBeforeFill(t *testing.T) {
	session := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	clk := clock.NewBacktest(session)
	clk.Set(session)

	var events []string
	var gotOrder order.Order
	var gotFill order.Fill
	m := mock.New(mock.Config{
		Portfolio: portfolio.NewBacktest(10_000),
		Bars: fillBars{
			"AAPL": {Symbol: "AAPL", Timestamp: session, Open: 100, High: 110, Low: 90, Close: 105},
		},
		Session: clock.NewSession(clk, published.New()),
		Fills: fillSinkFunc(func(f order.Fill) {
			events = append(events, "fill")
			gotFill = f
		}),
	})
	exec := execution.NewBroker(m).WithOrderSink(orderSinkFunc(func(o order.Order) {
		events = append(events, "order")
		gotOrder = o
	}))

	o := order.Order{ID: "bt-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market}
	if _, err := exec.Submit(context.Background(), o); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(events, []string{"order", "fill"}) {
		t.Fatalf("events=%v, want [order fill]", events)
	}
	if !reflect.DeepEqual(gotOrder, o) {
		t.Errorf("order sink got %+v, want %+v", gotOrder, o)
	}
	if gotFill.Symbol != "AAPL" || gotFill.OrderRef != "bt-1" {
		t.Errorf("fill=%+v, want the fill of AAPL order bt-1", gotFill)
	}
}
