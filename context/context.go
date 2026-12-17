// Package context provides the framework Context implementation. It is
// the only surface strategy code interacts with. All dependencies
// (Clock, Portfolio, MarketClient, UniverseClient, Config, Logger,
// TradingDayFunc) are injected; there is no mode branching.
package context

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/market"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
	"github.com/marcuspeh/trading-framework/universe"
)

// Portfolio is the local Portfolio used by Context. Concrete types live
// in the portfolio/ package.
type Portfolio = portfolio.Portfolio

// MarketClient is the framework's market-data dependency. The clients/
// package supplies the real adapter.
type MarketClient = market.Client

// TradingDayFunc is the signature of an exchange-calendar predicate.
type TradingDayFunc = portfolio.TradingDayFunc

// Config is the strategy-facing configuration interface.
type Config = job.Config

// Logger is the structured logger exposed to strategy code.
type Logger = job.Logger

type ctx struct {
	clock      clock.Clock
	session    *clock.Session
	portfolio  Portfolio
	market     MarketClient
	universe   universe.Client
	config     Config
	logger     Logger
	tradingDay TradingDayFunc
	mode       job.Mode
	broker     job.OrderBroker

	barCacheMu sync.Mutex
	barCache   map[string]map[string]barCacheEntry
}

// barCacheEntry holds the bars fetched for one symbol and one session.
//
// The session is recorded explicitly because the newest bar is dated by
// its trading day, which is often earlier than the day the fetch was
// made - a fetch made on a Monday returns Friday's bar - so it cannot
// stand in for "these bars were fetched for this session".
type barCacheEntry struct {
	asOf time.Time
	bars []order.Bar
}

// New constructs a Context. All dependencies are required except
// IsTradingDay (defaults to the exchange calendar's trading days) and
// Mode (defaults to
// ModeBacktest).
func New(opts Options) (job.Context, error) {
	err := opts.Validate()
	if err != nil {
		return nil, err
	}

	return &ctx{
		clock:      opts.Clock,
		session:    opts.GetSession(),
		portfolio:  opts.Portfolio,
		market:     opts.Market,
		universe:   opts.Universe,
		config:     opts.Config,
		logger:     opts.Logger,
		tradingDay: opts.GetIsTradingDay(),
		mode:       opts.GetMode(),
		broker:     opts.Broker,
		barCache:   map[string]map[string]barCacheEntry{},
	}, nil
}

func (c *ctx) Today() time.Time {
	return c.clock.Today()
}

func (c *ctx) Now() time.Time {
	return c.clock.Now()
}

func (c *ctx) Mode() job.Mode {
	return c.mode
}

// Bars returns the most recent bars for each of the symbols, ending on
// the session the clock is anchored to.
//
// The anchor is the most recent session whose close has passed, so a
// job that fires before the close reads the previous session and a job
// that fires at or after the close reads the current one. A strategy
// can never see a bar that had not been printed yet.
//
// The symbols are fetched in one batch request. The market-data-service
// answers a batch by fetching its symbols concurrently, so a strategy
// that reads the history of a whole universe pays for it in one round
// trip rather than one request per name.
//
// A symbol with less history than was asked for - or with none at all
// - is left out of the map, so an indicator is never silently computed
// over fewer bars than asked for. A symbol with no bar for the session
// is left out for the same reason: it has no price for the session,
// and a stale close handed over as if it were the session's would size
// an order the broker cannot fill. The error is for a request the
// framework could not make at all: an empty list of symbols, a
// lookback that is not positive, or a blank symbol.
//
// The returned bars are shared with the market client and the Context's
// own cache, not copied for the caller: a strategy must read them and
// not write to them.
func (c *ctx) Bars(symbols []string, lookback int) (map[string][]order.Bar, error) {
	if len(symbols) == 0 {
		return nil, errInvalid("symbols are required")
	}
	if lookback <= 0 {
		return nil, errInvalid("lookback must be > 0")
	}
	for _, symbol := range symbols {
		if symbol == "" {
			return nil, errInvalid("symbol is required")
		}
	}

	asOf := c.session.Anchor(c.clock.Now())
	session := sessionKey(asOf)

	out := make(map[string][]order.Bar, len(symbols))

	// A symbol asked for twice is fetched once, and a symbol already
	// read for this session is served from the cache.
	var need []string
	seen := make(map[string]bool, len(symbols))
	for _, symbol := range symbols {
		if seen[symbol] {
			continue
		}
		seen[symbol] = true

		if bars, ok := c.cachedBars(symbol, lookback, asOf, session); ok {
			out[symbol] = bars
			continue
		}
		need = append(need, symbol)
	}
	if len(need) == 0 {
		return out, nil
	}

	fetched, err := c.market.BarsBatch(context.Background(), need, lookback, asOf)
	if err != nil {
		return nil, err
	}

	asOfY, asOfM, asOfD := asOf.Date()
	for symbol, bars := range fetched {
		if !seen[symbol] {
			continue
		}
		if !barsSortedByTimestamp(bars) {
			sort.SliceStable(bars, func(i, j int) bool {
				return bars[i].Timestamp.Before(bars[j].Timestamp)
			})
		}

		if len(bars) < lookback {
			// The symbol has a shorter history than was asked for, so
			// it is left out rather than silently computed over fewer
			// bars than asked for.
			//
			// The short series is cached only when its newest bar is
			// the session's own: a stale series cached under this
			// session would be served to a later, smaller lookback as
			// if it were current.
			if len(bars) > 0 && sameDateYMD(bars[len(bars)-1].Timestamp, asOfY, asOfM, asOfD) {
				c.storeBars(symbol, asOf, session, bars)
			}
			continue
		}

		if !sameDateYMD(bars[len(bars)-1].Timestamp, asOfY, asOfM, asOfD) {
			// The symbol has no bar for the session, so it has no
			// price for it. A stale close handed over as if it were
			// the session's would size an order the broker cannot
			// fill, so the symbol is left out and the gap is said out
			// loud.
			//
			// The series is not cached either: it would otherwise be
			// served again for this session, stale close and all.
			c.logger.Warn("symbol has no bar for the session",
				"symbol", symbol,
				"session", asOf.Format("2006-01-02"),
				"last_bar", bars[len(bars)-1].Timestamp.Format("2006-01-02"),
			)
			continue
		}

		c.storeBars(symbol, asOf, session, bars)
		out[symbol] = bars[len(bars)-lookback : len(bars) : len(bars)]
	}

	return out, nil
}

// cachedBars returns the bars cached for a symbol and session.
//
// A cached entry is reusable when it was fetched for the same session
// and holds at least as many bars as were asked for. Anything else - a
// different session, or a shorter history than requested - needs a
// fresh fetch.
func (c *ctx) cachedBars(symbol string, lookback int, asOf time.Time, session string) ([]order.Bar, bool) {
	c.barCacheMu.Lock()
	cached, ok := c.barCache[symbol][session]
	c.barCacheMu.Unlock()

	if !ok || !sameDate(cached.asOf, asOf) || len(cached.bars) < lookback {
		return nil, false
	}
	return cached.bars[len(cached.bars)-lookback : len(cached.bars) : len(cached.bars)], true
}

// storeBars caches the bars fetched for a symbol and session.
func (c *ctx) storeBars(symbol string, asOf time.Time, session string, bars []order.Bar) {
	c.barCacheMu.Lock()
	if c.barCache[symbol] == nil {
		c.barCache[symbol] = map[string]barCacheEntry{}
	}
	c.barCache[symbol][session] = barCacheEntry{asOf: asOf, bars: bars}
	// The anchor only moves forward, so a session older than this one
	// will never be read again. Dropping it keeps the cache the size of
	// the symbols in play rather than the size of the backtest.
	for key := range c.barCache[symbol] {
		if key < session {
			delete(c.barCache[symbol], key)
		}
	}
	c.barCacheMu.Unlock()
}

// barsSortedByTimestamp reports whether a series is already in
// chronological order.
func barsSortedByTimestamp(bars []order.Bar) bool {
	for i := 1; i < len(bars); i++ {
		if bars[i].Timestamp.Before(bars[i-1].Timestamp) {
			return false
		}
	}
	return true
}

func (c *ctx) Constituents(etf string) ([]string, error) {
	if etf == "" {
		return nil, errInvalid("etf is required")
	}
	syms, err := c.universe.Constituents(context.Background(), etf, c.clock.Today())
	if err != nil {
		return nil, err
	}
	out := make([]string, len(syms))
	copy(out, syms)
	return out, nil
}

func (c *ctx) IsTradingDay(date time.Time) bool {
	return c.tradingDay(date)
}

func (c *ctx) Position(symbol string) order.Position {
	return c.portfolio.Position(symbol)
}

func (c *ctx) Positions() []order.Position {
	ps := c.portfolio.Positions()
	out := make([]order.Position, len(ps))
	copy(out, ps)
	return out
}

func (c *ctx) Cash() float64 {
	return c.portfolio.Cash()
}

// CashKnown reports whether the cash balance is known.
//
// A live account whose cash could not be derived has no cash the
// strategy should spend: the figure reads as zero, and zero would
// look like an account holding nothing.
func (c *ctx) CashKnown() bool {
	return c.portfolio.CashKnown()
}

func (c *ctx) PortfolioValue() float64 {
	return c.portfolio.Value()
}

func (c *ctx) Config() Config {
	return c.config
}

func (c *ctx) Logger() Logger {
	return c.logger
}

// OpenOrders returns the orders resting at the broker.
func (c *ctx) OpenOrders() ([]order.Order, error) {
	if c.broker == nil {
		return nil, errMissing("broker")
	}
	return c.broker.OpenOrders(context.Background())
}

// CancelOrder cancels a resting order by its id.
func (c *ctx) CancelOrder(orderID string) error {
	if c.broker == nil {
		return errMissing("broker")
	}
	return c.broker.Cancel(context.Background(), orderID)
}

// UpdateOrder changes the limit price of a resting order.
func (c *ctx) UpdateOrder(orderID string, limit float64) error {
	if c.broker == nil {
		return errMissing("broker")
	}
	return c.broker.Update(context.Background(), orderID, limit)
}

// The bar cache is keyed by the session the bars were fetched for, so
// it invalidates itself when the session rolls forward. There is no
// reset to call: a job that reads the same session twice is served
// from the cache, and a job that reads a new session is not.
