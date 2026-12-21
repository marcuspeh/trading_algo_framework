package execution

import (
	"context"
	"fmt"
	"strconv"

	"github.com/marcuspeh/trading-framework/broker"
	"github.com/marcuspeh/trading-framework/fills"
	"github.com/marcuspeh/trading-framework/order"
)

// Broker is the framework's Executor.
//
// It is the only executor: a backtest and a live run differ only in
// which broker.Client they talk to. The order translation - an
// order.Order into a market, limit or bracket request - happens here,
// once, so both modes send the same thing.
type Broker struct {
	client    Client
	fills     *fills.Registry
	orderSink order.OrderSink
}

// NewBroker returns an Executor that submits to the given broker.
func NewBroker(c Client) *Broker {
	return &Broker{client: c}
}

// WithFills remembers the orders the broker places, so the fill a live
// broker reports later can be named.
//
// The registry is optional: without one, the fills of a live run are
// still reported by the broker, but nothing here ties them to the
// orders that placed them.
func (e *Broker) WithFills(reg *fills.Registry) *Broker {
	e.fills = reg
	return e
}

// WithOrderSink reports every order the executor submits to a sink.
//
// The hook fires after the order is validated and immediately before
// the broker call, so a fill can never arrive before the sink has seen
// the order that produced it. A panic in a directly attached sink
// propagates and prevents the broker submission; wrap sinks in
// MultiSink for panic isolation. The sink is optional: without one the
// executor still submits.
func (e *Broker) WithOrderSink(sink order.OrderSink) *Broker {
	e.orderSink = sink
	return e
}

// announce tells the order sink about an order about to be submitted.
func (e *Broker) announce(o order.Order) {
	if e.orderSink != nil {
		e.orderSink.OnOrder(o)
	}
}

// Client returns the broker the executor submits to.
func (e *Broker) Client() Client { return e.client }

// Submit places an order with the broker.
//
// The broker acknowledges the order; it reports fills asynchronously,
// so the result carries the broker's order id rather than a fill.
func (e *Broker) Submit(ctx context.Context, o order.Order) (order.Result, error) {
	if e.client == nil {
		return order.Result{}, fmt.Errorf("executor: no broker client")
	}
	if o.Symbol == "" {
		return order.Result{}, fmt.Errorf("executor: empty symbol")
	}
	if o.Quantity <= 0 {
		return order.Result{}, fmt.Errorf("executor: non-positive quantity")
	}

	// The broker takes a whole number of shares.
	qty := int(o.Quantity)
	if float64(qty) != o.Quantity {
		return order.Result{}, fmt.Errorf(
			"executor: quantity %v is not a whole number of shares", o.Quantity)
	}

	// The broker places a bracket or nothing: a lone protective leg
	// would be silently dropped on the way there, so the order is
	// refused instead.
	if (o.TakeProfit != nil || o.StopLoss != nil) && !o.IsBracket() {
		return order.Result{}, fmt.Errorf(
			"executor: a protective order requires both a take-profit and a stop-loss")
	}

	base := broker.OrderRequest{
		Contract:      broker.Contract{Symbol: o.Symbol},
		Action:        o.Side.String(),
		TotalQuantity: qty,
		OrderRef:      o.ID,
		OutsideRth:    o.OutsideRTH,
	}

	key, err := idempotencyKey(o)
	if err != nil {
		return order.Result{}, err
	}

	switch {
	case o.IsBracket():
		if o.Type != order.Limit || o.Limit == nil || *o.Limit <= 0 {
			return order.Result{}, fmt.Errorf(
				"executor: a bracket order requires a positive limit price")
		}
		if *o.TakeProfit <= 0 || *o.StopLoss <= 0 {
			return order.Result{}, fmt.Errorf(
				"executor: protective legs require positive prices")
		}
		if !bracketLegsValid(o) {
			return order.Result{}, fmt.Errorf(
				"executor: a bracket's take-profit and stop-loss must bracket the limit price")
		}
		e.announce(o)
		res, err := e.client.PlaceBracketOrder(ctx, broker.BracketOrderRequest{
			OrderRequest: base,
			LmtPrice:     *o.Limit,
			TPPrice:      *o.TakeProfit,
			SLPrice:      *o.StopLoss,
			ParentTIF:    o.TimeInForce(),
		}, key)
		if err != nil {
			return order.Result{}, err
		}
		if res == nil {
			return order.Result{}, fmt.Errorf("executor: nil broker response")
		}
		e.record(res.ParentPermId, o)
		return e.result(res.ParentOrderId), nil

	case o.Type == order.Market:
		e.announce(o)
		res, err := e.client.PlaceMarketOrder(ctx, broker.MarketOrderRequest{OrderRequest: base}, key)
		if err != nil {
			return order.Result{}, err
		}
		if res == nil {
			return order.Result{}, fmt.Errorf("executor: nil broker response")
		}
		e.record(res.PermId, o)
		return e.result(res.OrderId), nil

	case o.Type == order.Limit:
		if o.Limit == nil || *o.Limit <= 0 {
			return order.Result{}, fmt.Errorf("executor: limit order requires a positive price")
		}
		e.announce(o)
		res, err := e.client.PlaceLimitOrder(ctx, broker.LimitOrderRequest{
			OrderRequest: base,
			LmtPrice:     *o.Limit,
			TIF:          o.TimeInForce(),
		}, key)
		if err != nil {
			return order.Result{}, err
		}
		if res == nil {
			return order.Result{}, fmt.Errorf("executor: nil broker response")
		}
		e.record(res.PermId, o)
		return e.result(res.OrderId), nil

	default:
		return order.Result{}, fmt.Errorf("executor: unsupported order type")
	}
}

// record remembers an order under the broker's permanent id.
//
// The id is what the broker's fill report names the order by, so a fill
// can be logged against the order that filled.
func (e *Broker) record(permID int, o order.Order) {
	if e.fills == nil {
		return
	}
	e.fills.Record(permID, o)
}

// result builds the result of a submission.
//
// A broker that fills at once can say at what price, which is what a
// backtest reports. A live broker fills asynchronously and reports
// fills through its own channels, so the result carries only the
// broker's order id.
func (e *Broker) result(orderID int) order.Result {
	res := order.Result{ID: strconv.Itoa(orderID)}
	if reporter, ok := e.client.(broker.FillReporter); ok {
		if price, ok := reporter.FillPrice(orderID); ok {
			res.Filled = true
			res.FillPrice = price
		}
	}
	return res
}

// Positions returns the broker's positions.
func (e *Broker) Positions(ctx context.Context) ([]order.Position, error) {
	if e.client == nil {
		return nil, fmt.Errorf("executor: no broker client")
	}
	bps, err := e.client.GetPositions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]order.Position, 0, len(bps))
	for _, bp := range bps {
		out = append(out, toFrameworkPosition(bp))
	}
	return out, nil
}

// OpenOrders returns the orders resting at the broker.
func (e *Broker) OpenOrders(ctx context.Context) ([]order.Order, error) {
	if e.client == nil {
		return nil, fmt.Errorf("executor: no broker client")
	}
	bos, err := e.client.GetOpenOrders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]order.Order, 0, len(bos))
	for _, bo := range bos {
		out = append(out, toFrameworkOpenOrder(bo))
	}
	return out, nil
}

// Cancel cancels a resting order.
func (e *Broker) Cancel(ctx context.Context, orderID string) error {
	if e.client == nil {
		return fmt.Errorf("executor: no broker client")
	}
	id, err := strconv.Atoi(orderID)
	if err != nil {
		return fmt.Errorf("executor: invalid order id %q", orderID)
	}
	return e.client.CancelOrder(ctx, id)
}

// Update changes the limit price of a resting order.
func (e *Broker) Update(ctx context.Context, orderID string, limit float64) error {
	if e.client == nil {
		return fmt.Errorf("executor: no broker client")
	}
	id, err := strconv.Atoi(orderID)
	if err != nil {
		return fmt.Errorf("executor: invalid order id %q", orderID)
	}
	if limit <= 0 {
		return fmt.Errorf("executor: limit price must be positive")
	}
	_, err = e.client.UpdateOrder(ctx, id, broker.UpdateOrderRequest{LmtPrice: &limit})
	return err
}

// bracketLegsValid reports whether a bracket's legs sit on the right
// sides of its entry price for the order's side.
func bracketLegsValid(o order.Order) bool {
	if o.Limit == nil || o.TakeProfit == nil || o.StopLoss == nil {
		return false
	}
	limit := *o.Limit
	if o.Side == order.Buy {
		return *o.TakeProfit > limit && *o.StopLoss < limit
	}
	return *o.TakeProfit < limit && *o.StopLoss > limit
}

// toFrameworkPosition maps a broker position to the framework's.
func toFrameworkPosition(p broker.PositionResponse) order.Position {
	return order.Position{Symbol: p.Symbol, Quantity: p.Quantity, AvgPrice: p.AverageCost}
}

// toFrameworkOpenOrder maps a resting broker order to the framework's.
func toFrameworkOpenOrder(o broker.OpenOrderResponse) order.Order {
	ord := order.Order{
		ID:       strconv.Itoa(o.OrderId),
		Symbol:   o.Symbol,
		Quantity: o.TotalQuantity,
		Type:     order.Market,
	}
	if o.Action == "BUY" {
		ord.Side = order.Buy
	} else if o.Action == "SELL" {
		ord.Side = order.Sell
	}
	if o.LmtPrice != nil {
		limit := *o.LmtPrice
		ord.Type = order.Limit
		ord.Limit = &limit
	}
	return ord
}
