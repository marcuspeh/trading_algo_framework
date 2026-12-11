// Package job is the strategy execution abstraction. A Job runs at a
// scheduled time, receives a Context and the current date (sourced from
// the injected Clock), and may return zero or more orders.
//
// There is no OnDay/OnStart/OnEnd lifecycle; everything a strategy wants
// to execute is a Job.
package job

import (
	"context"
	"errors"
	"time"

	"github.com/marcuspeh/trading-framework/order"
)

// Mode identifies which stack the strategy is running against.
type Mode string

const (
	// ModeBacktest means orders are simulated against historical bars.
	ModeBacktest Mode = "backtest"
	// ModeLive means orders are sent to a real broker.
	ModeLive Mode = "live"
)

func (m Mode) String() string { return string(m) }

// Handler is the single strategy execution abstraction.
type Handler func(ctx Context, date time.Time) ([]order.Order, error)

// JobHandler is an alias for Handler, kept for readability at call sites.
type JobHandler = Handler

// Job is a registered unit of strategy work.
type Job struct {
	Name string
	// Time is when the job fires. Use Time for a fixed wall-clock time,
	// or AtClose/BeforeClose/AtOpen for a slot tied to the session.
	Time    Slot
	Handler Handler
}

// Context is the read-only strategy-facing surface; the framework provides
// a concrete implementation behind this interface.
type Context interface {
	Today() time.Time
	Now() time.Time
	// Mode reports whether the strategy is running in backtest or live
	// mode. The framework guarantees both stacks behave identically, so
	// strategies rarely need it.
	Mode() Mode
	// Bars returns the most recent bars for each of the symbols.
	//
	// The symbols are fetched concurrently, so a strategy that reads
	// the history of a whole universe does not pay for it one name at
	// a time.
	//
	// A symbol the market could not serve - no history at all, or less
	// than the lookback asked for - is left out of the map. The error
	// is for a request the framework could not make at all.
	Bars(symbols []string, lookback int) (map[string][]order.Bar, error)
	Constituents(etf string) ([]string, error)
	IsTradingDay(date time.Time) bool
	Position(symbol string) order.Position
	Positions() []order.Position
	Cash() float64
	// CashKnown reports whether the cash balance is known.
	//
	// A cash balance that could not be established reads as zero, and
	// zero is a balance like any other. A live account whose positions
	// have no mark has no cash the framework can vouch for, and a
	// strategy that sizes an order off that zero would skip an entry
	// it could have made. Ask before you spend the cash.
	CashKnown() bool
	PortfolioValue() float64
	Config() Config
	Logger() Logger

	// OpenOrders returns the orders resting at the broker. It is how a
	// strategy inspects the entry orders it left behind.
	OpenOrders() ([]order.Order, error)
	// CancelOrder cancels a resting order by its id.
	CancelOrder(orderID string) error
	// UpdateOrder changes the limit price of a resting order.
	UpdateOrder(orderID string, limit float64) error
}

// OrderBroker is the narrow view of the broker that the Context needs
// to manage resting orders. It lives in the job package so the context
// implementation does not have to depend on the execution package.
type OrderBroker interface {
	OpenOrders(ctx context.Context) ([]order.Order, error)
	Cancel(ctx context.Context, orderID string) error
	Update(ctx context.Context, orderID string, limit float64) error
}

// Config and Logger interfaces are satisfied by user-provided adapters.
type Config interface {
	Get(key string) (string, error)
}

type Logger interface {
	Info(msg string, fields ...any)
	Warn(msg string, fields ...any)
	Error(msg string, fields ...any)
}

// ErrNotFound is returned by Context implementations when a resource is
// not available.
var ErrNotFound = errors.New("not found")

// ErrInvalidJob is returned when a Job fails validation.
type ErrInvalidJob struct {
	Name   string
	Reason string
}

func (e ErrInvalidJob) Error() string {
	return "invalid job " + e.Name + ": " + e.Reason
}

func (j Job) Validate() error {
	if j.Name == "" {
		return ErrInvalidJob{Name: j.Name, Reason: "name is required"}
	}
	if j.Handler == nil {
		return ErrInvalidJob{Name: j.Name, Reason: "handler is required"}
	}
	if err := j.Time.Validate(); err != nil {
		return ErrInvalidJob{Name: j.Name, Reason: err.Error()}
	}
	return nil
}
