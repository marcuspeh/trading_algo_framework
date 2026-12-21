package order_test

import (
	"reflect"
	"testing"

	"github.com/marcuspeh/trading-framework/order"
)

type fillRecorder struct {
	fills []order.Fill
}

func (r *fillRecorder) OnFill(f order.Fill) { r.fills = append(r.fills, f) }

type orderRecorder struct {
	orders []order.Order
}

func (r *orderRecorder) OnOrder(o order.Order) { r.orders = append(r.orders, o) }

type bothRecorder struct {
	fills  []order.Fill
	orders []order.Order
}

func (r *bothRecorder) OnFill(f order.Fill)   { r.fills = append(r.fills, f) }
func (r *bothRecorder) OnOrder(o order.Order) { r.orders = append(r.orders, o) }

type panicSink struct{}

func (panicSink) OnFill(order.Fill)   { panic("fill sink boom") }
func (panicSink) OnOrder(order.Order) { panic("order sink boom") }

// A fill reaches every sink that receives fills and no sink that only
// receives orders.
func TestMultiSink_FansOutFills(t *testing.T) {
	fillOnly := &fillRecorder{}
	both := &bothRecorder{}
	orderOnly := &orderRecorder{}
	m := order.NewMultiSink(fillOnly, nil, orderOnly, both)

	f := order.Fill{
		Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100,
		OrderRef: "o-1", ExternalID: "x-1",
	}
	m.OnFill(f)

	if got := fillOnly.fills; len(got) != 1 || !reflect.DeepEqual(got[0], f) {
		t.Errorf("fill-only sink got %+v, want the fill", got)
	}
	if got := both.fills; len(got) != 1 || !reflect.DeepEqual(got[0], f) {
		t.Errorf("both sink got %+v, want the fill", got)
	}
	if len(orderOnly.orders) != 0 {
		t.Errorf("order-only sink received %d orders from a fill", len(orderOnly.orders))
	}
}

// An order reaches every sink that receives orders and no sink that only
// receives fills.
func TestMultiSink_FansOutOrders(t *testing.T) {
	fillOnly := &fillRecorder{}
	both := &bothRecorder{}
	orderOnly := &orderRecorder{}
	m := order.NewMultiSink(fillOnly, both, orderOnly)

	limit := 99.0
	o := order.Order{
		ID: "o-1", Symbol: "MSFT", Side: order.Sell, Quantity: 5,
		Type: order.Limit, Limit: &limit,
	}
	m.OnOrder(o)

	if got := both.orders; len(got) != 1 || !reflect.DeepEqual(got[0], o) {
		t.Errorf("both sink got %+v, want the order", got)
	}
	if got := orderOnly.orders; len(got) != 1 || !reflect.DeepEqual(got[0], o) {
		t.Errorf("order-only sink got %+v, want the order", got)
	}
	if len(fillOnly.fills) != 0 {
		t.Errorf("fill-only sink received %d fills from an order", len(fillOnly.fills))
	}
}

// A sink that panics does not stop the sinks after it from receiving the
// event, for either fills or orders.
func TestMultiSink_PanickingSinkDoesNotStopOthers(t *testing.T) {
	firstFill, lastFill := &fillRecorder{}, &fillRecorder{}
	firstOrder, lastOrder := &orderRecorder{}, &orderRecorder{}
	m := order.NewMultiSink(firstFill, firstOrder, panicSink{}, lastFill, lastOrder)

	f := order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 10}
	m.OnFill(f)
	if len(firstFill.fills) != 1 || len(lastFill.fills) != 1 {
		t.Errorf("fills reached first=%d last=%d, want 1 and 1",
			len(firstFill.fills), len(lastFill.fills))
	}

	o := order.Order{ID: "o-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10}
	m.OnOrder(o)
	if len(firstOrder.orders) != 1 || !reflect.DeepEqual(firstOrder.orders[0], o) {
		t.Errorf("first order sink got %+v, want the order", firstOrder.orders)
	}
	if len(lastOrder.orders) != 1 || !reflect.DeepEqual(lastOrder.orders[0], o) {
		t.Errorf("last order sink got %+v, want the order", lastOrder.orders)
	}
}

// The zero value, a nil pointer and nil constructor arguments are all
// safe and discard what they receive.
func TestMultiSink_ZeroValueAndNilSinksAreSafe(t *testing.T) {
	var zero order.MultiSink
	zero.OnFill(order.Fill{Symbol: "AAPL"})
	zero.OnOrder(order.Order{Symbol: "AAPL"})

	var nilSink *order.MultiSink
	nilSink.OnFill(order.Fill{Symbol: "AAPL"})
	nilSink.OnOrder(order.Order{Symbol: "AAPL"})

	empty := order.NewMultiSink(nil, nil)
	empty.OnFill(order.Fill{Symbol: "AAPL"})
	empty.OnOrder(order.Order{Symbol: "AAPL"})
}

// A sink that implements both interfaces receives both kinds of event.
func TestMultiSink_BothSinkReceivesFillAndOrder(t *testing.T) {
	both := &bothRecorder{}
	m := order.NewMultiSink(both)

	f := order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 10}
	o := order.Order{ID: "o-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10}
	m.OnFill(f)
	m.OnOrder(o)

	if len(both.fills) != 1 || len(both.orders) != 1 {
		t.Fatalf("both sink got fills=%d orders=%d, want 1 and 1",
			len(both.fills), len(both.orders))
	}
}
