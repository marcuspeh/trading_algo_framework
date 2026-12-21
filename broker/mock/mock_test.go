package mock_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/broker"
	"github.com/marcuspeh/trading-framework/broker/mock"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
)

// bars is a fixed set of daily bars, keyed by date.
type bars map[string]order.Bar

func (b bars) Bar(symbol string, date time.Time) (order.Bar, bool) {
	bar, ok := b[date.Format("2006-01-02")]
	if !ok {
		return order.Bar{}, false
	}
	bar.Symbol = symbol
	return bar, true
}

// session builds a session whose clock reads the given moment.
//
// The backtest clock normalises a seed to midnight, so the time is set
// explicitly - a mock placed at 09:00 must anchor to the session
// before it, not to the same session.
func session(t *testing.T, at time.Time) *clock.Session {
	t.Helper()
	clk := clock.NewBacktest(at)
	clk.Set(at)
	return clock.NewSession(clk, published.New())
}

func day(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, calendar.NYSE)
}

// A market order fills at the close of the session the strategy is
// reading - the same price it saw.
func TestMock_MarketOrderFillsAtTheSessionClose(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 100, High: 210, Low: 195, Close: 205},
		},
		Session: session(t, at),
	})

	_, err := m.PlaceMarketOrder(context.Background(), broker.MarketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}

	pos := p.Position("AAPL")
	if pos.Quantity != 10 {
		t.Fatalf("quantity=%f want 10", pos.Quantity)
	}
	if pos.AvgPrice != 205 {
		t.Errorf("fill price=%f want the session close 205", pos.AvgPrice)
	}
	if cash := p.Cash(); cash != 10_000-10*205 {
		t.Errorf("cash=%f", cash)
	}
}

// A resting limit order is never evaluated against a session that
// closed before it was submitted: an order must not fill at a price
// printed before it existed.
func TestMock_LimitOrderDoesNotFillAtAPreExistingPrice(t *testing.T) {
	// The order is submitted at 09:00 on Jan 3, so the session it is
	// first evaluated against is Jan 3's.
	at := time.Date(2024, 1, 3, 9, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-02": {Timestamp: day(2024, 1, 2), Open: 100, High: 110, Low: 90, Close: 95},
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 100, High: 110, Low: 90, Close: 95},
		},
		Session: session(t, at),
	})

	limit := 100.0
	res, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: limit,
		TIF:      "GTC",
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "Submitted" {
		t.Fatalf("status=%q want Submitted", res.Status)
	}

	// Evaluating Jan 2 - the session that closed before the order
	// existed - must not fill it, even though that bar's low was
	// below the limit.
	m.AdvanceSession(day(2024, 1, 2))
	if got := p.Position("AAPL").Quantity; got != 0 {
		t.Fatalf("the order filled at a price printed before it existed: qty=%f", got)
	}

	// Evaluating Jan 3 fills it, because that bar trades below the
	// limit too.
	m.AdvanceSession(day(2024, 1, 3))
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("quantity=%f want 10", got)
	}
}

// An order resting across sessions fills exactly once.
func TestMock_RestingOrderFillsExactlyOnce(t *testing.T) {
	at := time.Date(2024, 1, 3, 9, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 100, High: 110, Low: 90, Close: 105},
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 110, Low: 90, Close: 105},
		},
		Session: session(t, at),
	})

	limit := 95.0
	if _, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: limit,
		TIF:      "GTC",
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	m.AdvanceSession(day(2024, 1, 3))
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("quantity=%f want 10", got)
	}

	// The order is gone, so a later session must not fill it again.
	m.AdvanceSession(day(2024, 1, 4))
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("the order filled twice: qty=%f", got)
	}

	opens, err := m.GetOpenOrders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(opens) != 0 {
		t.Fatalf("expected no resting orders, got %d", len(opens))
	}
}

// A day order expires at the close of the session it was submitted for.
func TestMock_DayOrderExpires(t *testing.T) {
	at := time.Date(2024, 1, 3, 9, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 200, High: 210, Low: 195, Close: 205},
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 200, High: 210, Low: 195, Close: 205},
		},
		Session: session(t, at),
	})

	limit := 100.0
	if _, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: limit,
		TIF:      "DAY",
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	// Jan 3's session closes and the order does not trigger.
	m.AdvanceSession(day(2024, 1, 3))
	opens, err := m.GetOpenOrders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(opens) != 0 {
		t.Fatalf("a day order should have expired, %d still resting", len(opens))
	}
	if got := p.Position("AAPL").Quantity; got != 0 {
		t.Fatalf("quantity=%f want 0", got)
	}
}

// The same idempotency key returns the same order, the way a real
// broker does.
func TestMock_IdempotencyKeyIsHonoured(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Close: 100},
		},
		Session: session(t, at),
	})

	req := broker.MarketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
	}
	first, err := m.PlaceMarketOrder(context.Background(), req, "same-key")
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.PlaceMarketOrder(context.Background(), req, "same-key")
	if err != nil {
		t.Fatal(err)
	}
	if first.OrderId != second.OrderId {
		t.Errorf("the same key produced two orders: %d and %d", first.OrderId, second.OrderId)
	}
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Errorf("quantity=%f want 10", got)
	}
}

// A resting order's limit price can be changed.
func TestMock_UpdateOrder(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 110, Low: 90, Close: 105},
		},
		Session: session(t, at),
	})

	limit := 95.0
	res, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: limit,
		TIF:      "GTC",
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}

	newLimit := 85.0
	if _, err := m.UpdateOrder(context.Background(), res.OrderId, broker.UpdateOrderRequest{
		LmtPrice: &newLimit,
	}); err != nil {
		t.Fatal(err)
	}

	// The bar's low is 90, above the new limit, so the order must not
	// fill - it would have filled at the old limit of 95.
	m.AdvanceSession(day(2024, 1, 4))
	if got := p.Position("AAPL").Quantity; got != 0 {
		t.Fatalf("the order filled at the old limit: qty=%f", got)
	}
}

// A bracket's entry fills first, and its protective legs only become
// live afterwards.
func TestMock_BracketStopLossTriggersAfterTheEntryFills(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			// The entry triggers (low 96 is below the 102 limit) but
			// the stop at 95 is not reached.
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 105, Low: 96, Close: 100},
			// The next session reaches the stop.
			"2024-01-05": {Timestamp: day(2024, 1, 5), Open: 100, High: 102, Low: 80, Close: 90},
		},
		Session: session(t, at),
	})

	res, err := m.PlaceBracketOrder(context.Background(), broker.BracketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice:  102,
		TPPrice:   120,
		SLPrice:   95,
		ParentTIF: "GTC",
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if res.ParentOrderId == 0 {
		t.Error("the bracket was not acknowledged")
	}

	// The entry fills and the position opens.
	m.AdvanceSession(day(2024, 1, 4))
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("quantity=%f want 10", got)
	}

	// The stop triggers in the next session and closes the position.
	m.AdvanceSession(day(2024, 1, 5))
	pos := p.Position("AAPL")
	if pos.Quantity != 0 {
		t.Fatalf("quantity=%f want 0", pos.Quantity)
	}
}

// Slippage and commission are applied to a fill.
func TestMock_CostsAreApplied(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Close: 100},
		},
		Session:            session(t, at),
		SlippageBps:        10, // 0.1%
		Commission:         1,
		CommissionPerShare: 0.01,
	})

	if _, err := m.PlaceMarketOrder(context.Background(), broker.MarketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	// 100 + 0.1% = 100.1 per share, plus 1 + 10*0.01 commission.
	want := 10_000 - 10*100.1 - 1 - 10*0.01
	if got := p.Cash(); got < want-0.001 || got > want+0.001 {
		t.Errorf("cash=%f want %f", got, want)
	}
}

// A repeated idempotency key reports what actually happened to the
// order: a cancelled order is cancelled, not filled.
func TestMock_RepeatedKeyReportsTheRealStatus(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 110, Low: 90, Close: 105},
		},
		Session: session(t, at),
	})

	limit := 95.0
	res, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: limit,
		TIF:      "GTC",
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}

	if err := m.CancelOrder(context.Background(), res.OrderId); err != nil {
		t.Fatal(err)
	}

	again, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: limit,
		TIF:      "GTC",
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if again.OrderId != res.OrderId {
		t.Errorf("the repeated key produced a new order %d, want %d", again.OrderId, res.OrderId)
	}
	if again.Status != "Cancelled" {
		t.Errorf("status=%q want Cancelled", again.Status)
	}
}

// A stop-loss fires when the market falls through it, and fills at the
// stop or worse.
//
// Arming the stop as a limit order on the opposite side would fire it
// when the price rose to the stop instead, and would leave the
// position unprotected exactly when it needed protecting.
func TestMock_StopLossFiresOnADecline(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			// The entry fills here.
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 105, Low: 96, Close: 100},
			// The next session crashes through the 95 stop.
			"2024-01-05": {Timestamp: day(2024, 1, 5), Open: 94, High: 94, Low: 80, Close: 82},
		},
		Session: session(t, at),
	})

	if _, err := m.PlaceBracketOrder(context.Background(), broker.BracketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice:  102,
		TPPrice:   120,
		SLPrice:   95,
		ParentTIF: "GTC",
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	// The entry fills and the position opens.
	m.AdvanceSession(day(2024, 1, 4))
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("quantity=%f want 10", got)
	}

	// The market falls through the stop and the position closes.
	m.AdvanceSession(day(2024, 1, 5))
	if got := p.Position("AAPL").Quantity; got != 0 {
		t.Fatalf("the stop did not fire: quantity=%f", got)
	}
	// The entry filled at 100 and the stop at 94, the session's open,
	// which is below the stop.
	if got, want := p.Cash(), float64(10_000-10*100+10*94); got != want {
		t.Errorf("cash=%f want %f", got, want)
	}
}

// A take-profit fires when the market rises through it.
func TestMock_TakeProfitFiresOnARise(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 105, Low: 96, Close: 100},
			"2024-01-05": {Timestamp: day(2024, 1, 5), Open: 110, High: 125, Low: 108, Close: 122},
		},
		Session: session(t, at),
	})

	if _, err := m.PlaceBracketOrder(context.Background(), broker.BracketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice:  102,
		TPPrice:   120,
		SLPrice:   95,
		ParentTIF: "GTC",
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	m.AdvanceSession(day(2024, 1, 4))
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("quantity=%f want 10", got)
	}

	m.AdvanceSession(day(2024, 1, 5))
	if got := p.Position("AAPL").Quantity; got != 0 {
		t.Fatalf("the take-profit did not fire: quantity=%f", got)
	}
	// The entry filled at 100 and the take-profit at 120, the target,
	// not at the session's open of 110.
	if got, want := p.Cash(), float64(10_000-10*100+10*120); got != want {
		t.Errorf("cash=%f want %f", got, want)
	}
}

// The mock needs a session, and a session needs the exchange calendar
// for its boundaries. With neither, the mock panics rather than guess
// when a session ended.
func TestMock_NewRequiresASessionOrACalendar(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected a panic when neither a session nor a calendar is supplied")
		}
		msg, ok := r.(string)
		if !ok {
			t.Fatalf("panic value = %v want a string", r)
		}
		if !strings.Contains(msg, "session or a calendar") {
			t.Errorf("panic message = %q want it to name what is missing", msg)
		}
	}()
	mock.New(mock.Config{})
}

// A calendar alone is enough: the session's boundaries come from it.
func TestMock_NewAcceptsACalendar(t *testing.T) {
	m := mock.New(mock.Config{Calendar: published.New()})
	if m == nil {
		t.Fatal("expected a mock")
	}
}

// A fill is logged when it happens - not only when the order was
// submitted. A limit order rests for a session or more, so the fill
// is nowhere near the submission.
func TestMock_AFillIsLogged(t *testing.T) {
	at := time.Date(2024, 1, 3, 9, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	log := &captureLogger{}
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 100, High: 110, Low: 90, Close: 105},
		},
		Session: session(t, at),
		Logger:  log,
	})

	limit := 95.0
	if _, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: limit,
		TIF:      "GTC",
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	// The order has only been submitted; it has not filled yet.
	if len(log.lines) != 0 {
		t.Fatalf("the submission was logged as a fill: %v", log.lines)
	}

	m.AdvanceSession(day(2024, 1, 3))
	if len(log.lines) != 1 {
		t.Fatalf("fill log lines=%d want 1: %v", len(log.lines), log.lines)
	}
	for _, want := range []string{"order filled", "symbol=AAPL", "side=BUY", "qty=10", "price=95", "session=2024-01-03"} {
		if !strings.Contains(log.lines[0], want) {
			t.Errorf("fill log = %q want it to contain %q", log.lines[0], want)
		}
	}
}

// A market order fills at the submission, so its fill is logged too.
func TestMock_AMarketFillIsLogged(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	log := &captureLogger{}
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 100, High: 210, Low: 195, Close: 205},
		},
		Session: session(t, at),
		Logger:  log,
	})

	if _, err := m.PlaceMarketOrder(context.Background(), broker.MarketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	if len(log.lines) != 1 {
		t.Fatalf("fill log lines=%d want 1: %v", len(log.lines), log.lines)
	}
	for _, want := range []string{"order filled", "symbol=AAPL", "price=205", "session=2024-01-03"} {
		if !strings.Contains(log.lines[0], want) {
			t.Errorf("fill log = %q want it to contain %q", log.lines[0], want)
		}
	}
}

// fillSink keeps the fills the mock books.
type fillSink struct {
	fills []order.Fill
}

func (s *fillSink) OnFill(f order.Fill) {
	s.fills = append(s.fills, f)
}

func (s *fillSink) all() []order.Fill {
	return append([]order.Fill(nil), s.fills...)
}

// replayMockFills runs a fixed sequence of market, limit and bracket
// orders through a fresh mock and returns the fills it booked.
func replayMockFills(t *testing.T) []order.Fill {
	t.Helper()

	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(100_000)
	sink := &fillSink{}
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 100, High: 210, Low: 195, Close: 205},
			"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 105, Low: 96, Close: 100},
			"2024-01-05": {Timestamp: day(2024, 1, 5), Open: 100, High: 102, Low: 80, Close: 90},
		},
		Session: session(t, at),
		Fills:   sink,
	})

	ctx := context.Background()
	if _, err := m.PlaceMarketOrder(ctx, broker.MarketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
			OrderRef:      "mkt-1",
		},
	}, "key-mkt"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PlaceLimitOrder(ctx, broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 5,
			OrderRef:      "lim-1",
		},
		LmtPrice: 96,
		TIF:      "GTC",
	}, "key-lim"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PlaceBracketOrder(ctx, broker.BracketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
			OrderRef:      "brk-1",
		},
		LmtPrice:  102,
		TPPrice:   120,
		SLPrice:   95,
		ParentTIF: "GTC",
	}, "key-brk"); err != nil {
		t.Fatal(err)
	}

	m.AdvanceSession(day(2024, 1, 4))
	m.AdvanceSession(day(2024, 1, 5))
	return sink.all()
}

// Every fill carries the order's reference and a deterministic
// synthetic external id, including a bracket's protective leg, and a
// replay books the same fills.
func TestMock_FillsCarryDeterministicIdentity(t *testing.T) {
	first := replayMockFills(t)
	want := []struct {
		ref  string
		ext  string
		side order.Side
	}{
		{"mkt-1", "bt:mkt-1:1", order.Buy},
		{"lim-1", "bt:lim-1:2", order.Buy},
		{"brk-1", "bt:brk-1:3", order.Buy},
		{"brk-1", "bt:brk-1:4", order.Sell},
	}
	if len(first) != len(want) {
		t.Fatalf("fills=%d want %d: %+v", len(first), len(want), first)
	}
	for i, w := range want {
		got := first[i]
		if got.OrderRef != w.ref || got.ExternalID != w.ext || got.Side != w.side {
			t.Errorf("fill %d = %+v, want ref=%q ext=%q side=%v", i, got, w.ref, w.ext, w.side)
		}
	}

	second := replayMockFills(t)
	if !reflect.DeepEqual(first, second) {
		t.Errorf("replay booked different fills:\nfirst:  %+v\nsecond: %+v", first, second)
	}
}

// An order without a reference gets a synthetic one derived from its
// broker order id.
func TestMock_FillOrderRefFallsBackToOrderID(t *testing.T) {
	at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	sink := &fillSink{}
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 100, High: 210, Low: 195, Close: 205},
		},
		Session: session(t, at),
		Fills:   sink,
	})

	res, err := m.PlaceMarketOrder(context.Background(), broker.MarketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
	}, "key-1")
	if err != nil {
		t.Fatal(err)
	}

	fills := sink.all()
	if len(fills) != 1 {
		t.Fatalf("fills=%d want 1", len(fills))
	}
	wantRef := fmt.Sprintf("mock-%d", res.OrderId)
	if fills[0].OrderRef != wantRef {
		t.Errorf("OrderRef=%q want %q", fills[0].OrderRef, wantRef)
	}
	wantExt := fmt.Sprintf("bt:%s:1", wantRef)
	if fills[0].ExternalID != wantExt {
		t.Errorf("ExternalID=%q want %q", fills[0].ExternalID, wantExt)
	}
}

// A bracket submitted without a reference resolves one synthetic
// reference from its parent id, and its protective leg carries the
// same reference. Replaying it books the same fills.
func TestMock_BracketWithoutOrderRefSharesSyntheticRef(t *testing.T) {
	run := func() (int, []order.Fill) {
		at := time.Date(2024, 1, 3, 16, 0, 0, 0, calendar.NYSE)
		p := portfolio.NewBacktest(10_000)
		sink := &fillSink{}
		m := mock.New(mock.Config{
			Portfolio: p,
			Bars: bars{
				"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 105, Low: 96, Close: 100},
				"2024-01-05": {Timestamp: day(2024, 1, 5), Open: 100, High: 102, Low: 80, Close: 90},
			},
			Session: session(t, at),
			Fills:   sink,
		})
		res, err := m.PlaceBracketOrder(context.Background(), broker.BracketOrderRequest{
			OrderRequest: broker.OrderRequest{
				Contract:      broker.Contract{Symbol: "AAPL"},
				Action:        "BUY",
				TotalQuantity: 10,
			},
			LmtPrice:  102,
			TPPrice:   120,
			SLPrice:   95,
			ParentTIF: "GTC",
		}, "key-brk")
		if err != nil {
			t.Fatal(err)
		}
		m.AdvanceSession(day(2024, 1, 4))
		m.AdvanceSession(day(2024, 1, 5))
		return res.ParentOrderId, sink.all()
	}

	parentID, first := run()
	wantRef := fmt.Sprintf("mock-%d", parentID)
	if len(first) != 2 {
		t.Fatalf("fills=%d want 2: %+v", len(first), first)
	}
	for i, got := range first {
		wantExt := fmt.Sprintf("bt:%s:%d", wantRef, i+1)
		if got.OrderRef != wantRef || got.ExternalID != wantExt {
			t.Errorf("fill %d = %+v, want ref=%q ext=%q", i, got, wantRef, wantExt)
		}
	}
	if _, second := run(); !reflect.DeepEqual(first, second) {
		t.Errorf("replay booked different fills:\nfirst:  %+v\nsecond: %+v", first, second)
	}
}

// captureLogger keeps the lines it is given.
type captureLogger struct {
	lines []string
}

func (l *captureLogger) Info(msg string, fields ...any) {
	var b strings.Builder
	b.WriteString(msg)
	for i := 0; i+1 < len(fields); i += 2 {
		b.WriteString(" ")
		b.WriteString(fmt.Sprint(fields[i]))
		b.WriteString("=")
		b.WriteString(fmt.Sprint(fields[i+1]))
	}
	l.lines = append(l.lines, b.String())
}

// A day order fills when the session it was submitted for trades
// through its limit. It expires only when the market did not reach it.
func TestMock_DayOrderFillsWhenTheSessionTradesThroughIt(t *testing.T) {
	at := time.Date(2024, 1, 3, 9, 0, 0, 0, calendar.NYSE)
	p := portfolio.NewBacktest(10_000)
	m := mock.New(mock.Config{
		Portfolio: p,
		Bars: bars{
			"2024-01-03": {Timestamp: day(2024, 1, 3), Open: 200, High: 210, Low: 195, Close: 205},
		},
		Session: session(t, at),
	})

	if _, err := m.PlaceLimitOrder(context.Background(), broker.LimitOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "AAPL"},
			Action:        "BUY",
			TotalQuantity: 10,
		},
		LmtPrice: 200,
		TIF:      "DAY",
	}, "key-1"); err != nil {
		t.Fatal(err)
	}

	// Jan 3's session closes and its bar trades through the limit.
	m.AdvanceSession(day(2024, 1, 3))
	if got := p.Position("AAPL").Quantity; got != 10 {
		t.Fatalf("quantity=%f want 10: the day order did not fill", got)
	}
	opens, err := m.GetOpenOrders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(opens) != 0 {
		t.Fatalf("expected no resting orders, got %d", len(opens))
	}
}

// A bar that reaches both the take-profit and the stop-loss of a
// bracket resolves to the stop-loss when no one-minute bars are
// available.
//
// Which of the two came first is not knowable from a daily bar alone,
// and the choice has to be the same on every run: a backtest whose P&L
// depends on Go's map order is not reproducible.
func TestMock_BracketResolvesTheStopLossWhenBothLegsTrigger(t *testing.T) {
	for run := 0; run < 50; run++ {
		at := time.Date(2024, 1, 3, 9, 0, 0, 0, calendar.NYSE)
		p := portfolio.NewBacktest(10_000)
		m := mock.New(mock.Config{
			Portfolio: p,
			Bars: bars{
				"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 102, Low: 90, Close: 100},
				// High 130 reaches the target of 115; low 80 reaches
				// the stop of 90.
				"2024-01-05": {Timestamp: day(2024, 1, 5), Open: 100, High: 130, Low: 80, Close: 100},
			},
			Session: session(t, at),
		})

		if _, err := m.PlaceBracketOrder(context.Background(), broker.BracketOrderRequest{
			OrderRequest: broker.OrderRequest{
				Contract:      broker.Contract{Symbol: "AAPL"},
				Action:        "BUY",
				TotalQuantity: 10,
			},
			LmtPrice:  102,
			TPPrice:   115,
			SLPrice:   90,
			ParentTIF: "GTC",
		}, "key-1"); err != nil {
			t.Fatal(err)
		}

		// The entry fills at the session's open of 100.
		m.AdvanceSession(day(2024, 1, 4))
		if got := p.Position("AAPL").Quantity; got != 10 {
			t.Fatalf("run %d: quantity=%f want 10", run, got)
		}

		m.AdvanceSession(day(2024, 1, 5))
		if got := p.Position("AAPL").Quantity; got != 0 {
			t.Fatalf("run %d: quantity=%f want 0", run, got)
		}
		// The stop filled at 90. The target would have filled at 115.
		if got, want := p.Cash(), float64(10_000-10*100+10*90); got != want {
			t.Fatalf("run %d: cash=%f want %f (the stop-loss must win)", run, got, want)
		}
	}
}

// minuteBars is a fixed set of one-minute bars keyed by date.
type minuteBars map[string][]order.Bar

func (b minuteBars) MinuteBars(_ string, date time.Time) ([]order.Bar, bool) {
	bars, ok := b[date.Format("2006-01-02")]
	return bars, ok
}

// When both protective legs trigger on a daily bar, the one-minute
// bars of that session decide which leg fills first. If both legs
// trigger in the same minute bar, the stop-loss still wins.
func TestMock_BracketUsesMinuteBarsToResolveBothLegs(t *testing.T) {
	tests := []struct {
		name     string
		minutes  minuteBars
		wantCash float64
	}{
		{
			name: "take-profit hits first",
			minutes: minuteBars{
				"2024-01-05": {
					{Timestamp: time.Date(2024, 1, 5, 9, 31, 0, 0, calendar.NYSE), Open: 100, High: 116, Low: 100, Close: 110},
					{Timestamp: time.Date(2024, 1, 5, 9, 32, 0, 0, calendar.NYSE), Open: 110, High: 130, Low: 80, Close: 100},
				},
			},
			wantCash: 10_000 - 10*100 + 10*115,
		},
		{
			name: "stop-loss hits first",
			minutes: minuteBars{
				"2024-01-05": {
					{Timestamp: time.Date(2024, 1, 5, 9, 31, 0, 0, calendar.NYSE), Open: 100, High: 110, Low: 89, Close: 95},
					{Timestamp: time.Date(2024, 1, 5, 9, 32, 0, 0, calendar.NYSE), Open: 95, High: 130, Low: 80, Close: 100},
				},
			},
			wantCash: 10_000 - 10*100 + 10*90,
		},
		{
			name: "both legs hit in the same minute bar",
			minutes: minuteBars{
				"2024-01-05": {
					{Timestamp: time.Date(2024, 1, 5, 9, 31, 0, 0, calendar.NYSE), Open: 100, High: 120, Low: 85, Close: 100},
				},
			},
			wantCash: 10_000 - 10*100 + 10*90,
		},
		{
			name: "minute bars do not show either leg",
			minutes: minuteBars{
				"2024-01-05": {
					{Timestamp: time.Date(2024, 1, 5, 9, 31, 0, 0, calendar.NYSE), Open: 100, High: 110, Low: 95, Close: 100},
				},
			},
			wantCash: 10_000 - 10*100 + 10*90,
		},
		{
			name:     "no minute bars for the session",
			minutes:  minuteBars{},
			wantCash: 10_000 - 10*100 + 10*90,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			at := time.Date(2024, 1, 3, 9, 0, 0, 0, calendar.NYSE)
			p := portfolio.NewBacktest(10_000)
			m := mock.New(mock.Config{
				Portfolio: p,
				Bars: bars{
					"2024-01-04": {Timestamp: day(2024, 1, 4), Open: 100, High: 102, Low: 90, Close: 100},
					"2024-01-05": {Timestamp: day(2024, 1, 5), Open: 100, High: 130, Low: 80, Close: 100},
				},
				MinuteBars: tt.minutes,
				Session:    session(t, at),
			})

			if _, err := m.PlaceBracketOrder(context.Background(), broker.BracketOrderRequest{
				OrderRequest: broker.OrderRequest{
					Contract:      broker.Contract{Symbol: "AAPL"},
					Action:        "BUY",
					TotalQuantity: 10,
				},
				LmtPrice:  102,
				TPPrice:   115,
				SLPrice:   90,
				ParentTIF: "GTC",
			}, "key-1"); err != nil {
				t.Fatal(err)
			}

			m.AdvanceSession(day(2024, 1, 4))
			if got := p.Position("AAPL").Quantity; got != 10 {
				t.Fatalf("quantity=%f want 10", got)
			}

			m.AdvanceSession(day(2024, 1, 5))
			if got := p.Position("AAPL").Quantity; got != 0 {
				t.Fatalf("quantity=%f want 0", got)
			}
			if got := p.Cash(); got != tt.wantCash {
				t.Errorf("cash=%f want %f", got, tt.wantCash)
			}
		})
	}
}
