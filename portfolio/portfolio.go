// Package portfolio provides the Portfolio interface and its live and
// backtest implementations.
package portfolio

import (
	"time"

	"github.com/marcuspeh/trading-framework/order"
)

type Portfolio interface {
	Cash() float64
	// CashKnown reports whether the cash balance is known.
	//
	// A cash balance that could not be established reads as zero, and
	// zero is a balance like any other: a strategy that sizes an order
	// off the cash has to ask whether the figure is real before it
	// spends it.
	CashKnown() bool
	Position(symbol string) order.Position
	Positions() []order.Position
	Value() float64
}

// TradingDayFunc is the signature of an exchange-calendar predicate.
type TradingDayFunc func(date time.Time) bool
