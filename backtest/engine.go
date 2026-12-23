// Package backtest is the backtest engine. It drives the BacktestClock
// and the BacktestScheduler in deterministic chronological order. There
// is no real-time waiting.
package backtest

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/marcuspeh/trading-framework/broker"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/market"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/pipeline"
	"github.com/marcuspeh/trading-framework/portfolio"
	"github.com/marcuspeh/trading-framework/risk"
	"github.com/marcuspeh/trading-framework/scheduler"
	"github.com/marcuspeh/trading-framework/tearsheet"
)

// Engine drives a backtest run.
type Engine struct {
	clock        *clock.BacktestClock
	portfolio    *portfolio.Backtest
	scheduler    *scheduler.Backtest
	market       market.Client
	executor     execution.Executor
	risk         risk.Manager
	logger       job.Logger
	handler      scheduler.Handler
	isTradingDay portfolio.TradingDayFunc
	session      *clock.Session
	broker       broker.SessionAdvancer
	observer     tearsheet.Observer

	// lastSession is the most recent session the resting orders have
	// been evaluated against.
	lastSession time.Time

	// lastAnchor is the session of the last slot the run processed.
	lastAnchor time.Time

	// marked holds the symbols the last mark pass marked, so a
	// position that is already marked is not marked again.
	//
	// It holds what that pass marked and nothing else: a symbol that
	// is not open any more is not in it, so a position opened after
	// the pass is marked by the next one.
	marked map[string]bool

	start time.Time
	end   time.Time
}

// Config configures a backtest Engine.
type Config struct {
	Start     time.Time
	End       time.Time
	Market    market.Client
	Config    job.Config
	Logger    job.Logger
	Portfolio *portfolio.Backtest
	Executor  execution.Executor
	Risk      risk.Manager
	// Clock is the simulated clock the engine advances. It must be the
	// same instance the strategy Context and Executor were built with,
	// otherwise the Context would observe a frozen date. When nil, the
	// engine creates its own BacktestClock.
	Clock *clock.BacktestClock

	// IsTradingDay decides which dates are trading days. Jobs do not
	// fire on a non-trading day. When nil, every day is a trading day.
	IsTradingDay portfolio.TradingDayFunc

	// Session resolves the session a timestamp belongs to. It must be
	// the same Session the Context was built with.
	Session *clock.Session

	// Calendar is the exchange calendar. It is required when no
	// Session is supplied: the session's boundaries come from it.
	Calendar calendar.Provider

	// Broker is the simulated broker. When it implements
	// broker.SessionAdvancer, the engine tells it when a session has
	// closed so it can evaluate the orders resting at it.
	Broker broker.SessionAdvancer

	// Observer watches the run's portfolio value. It is optional: an
	// engine without one keeps the value to itself.
	Observer tearsheet.Observer
}

func New(cfg Config) (*Engine, error) {
	if cfg.Start.IsZero() || cfg.End.IsZero() {
		return nil, fmt.Errorf("backtest: Start and End are required")
	}
	if !cfg.End.After(cfg.Start) {
		return nil, fmt.Errorf("backtest: End must be after Start")
	}
	if cfg.Market == nil {
		return nil, fmt.Errorf("backtest: Market is required")
	}
	if cfg.Portfolio == nil {
		return nil, fmt.Errorf("backtest: Portfolio is required")
	}
	if cfg.Executor == nil {
		return nil, fmt.Errorf("backtest: Executor is required")
	}
	if cfg.Logger == nil {
		return nil, fmt.Errorf("backtest: Logger is required")
	}
	if cfg.Risk == nil {
		cfg.Risk = risk.NewBasic()
	}

	clk := cfg.Clock
	if clk == nil {
		clk = clock.NewBacktest(cfg.Start)
	}
	session := cfg.Session
	if session == nil {
		if cfg.Calendar == nil {
			return nil, fmt.Errorf("backtest: Calendar is required")
		}
		session = clock.NewSession(clk, cfg.Calendar)
	}
	// A calendar knows which days the exchange traded. When the caller
	// supplied one, the engine honours it: jobs do not fire on a
	// weekend or a holiday.
	isTradingDay := cfg.IsTradingDay
	if isTradingDay == nil {
		isTradingDay = session.IsTradingDay
	}
	e := &Engine{
		clock:        clk,
		portfolio:    cfg.Portfolio,
		scheduler:    scheduler.NewBacktest(cfg.Logger),
		market:       cfg.Market,
		executor:     cfg.Executor,
		risk:         cfg.Risk,
		logger:       cfg.Logger,
		start:        getDay(cfg.Start),
		end:          getDay(cfg.End),
		isTradingDay: isTradingDay,
		session:      session,
		broker:       cfg.Broker,
		observer:     cfg.Observer,
		marked:       map[string]bool{},
	}
	// The scheduler resolves close-relative slots against the same
	// session the engine does.
	e.scheduler.SetSession(session)
	e.handler = pipeline.Handler(cfg.Risk, cfg.Executor, cfg.Logger)
	return e, nil
}

// RegisterJob registers a Job on the backtest scheduler.
func (e *Engine) RegisterJob(j job.Job) error { return e.scheduler.Register(j) }

// Clock returns the injected Clock.
func (e *Engine) Clock() *clock.BacktestClock { return e.clock }

// Portfolio returns the simulated portfolio.
func (e *Engine) Portfolio() *portfolio.Backtest { return e.portfolio }

// Scheduler returns the backtest scheduler.
func (e *Engine) Scheduler() *scheduler.Backtest { return e.scheduler }

// Run executes the backtest. For each day in [Start, End], it advances
// the clock and tells the scheduler to fire every Job whose slot
// matches the current simulated time.
//
// A job's slot is resolved against the day being simulated, so a
// close-relative slot fires at 13:00 on an early-close day and 16:00
// on an ordinary one.
func (e *Engine) Run(parent context.Context, jc job.Context) error {
	if !e.scheduler.HasJobs() {
		return fmt.Errorf("backtest: no jobs registered")
	}

	// The run starts with the account it was given: the first point of
	// the equity curve is what the portfolio was worth before the
	// first trade.
	e.observeEquity(e.start)

	for cur := e.start; !cur.After(e.end); cur = cur.AddDate(0, 0, 1) {
		if err := parent.Err(); err != nil {
			// A cancelled run is not a finished one: the caller is
			// told, so a partial equity curve is never read as the
			// whole run's.
			return err
		}

		// The exchange is closed on weekends and holidays: no job
		// fires and no mark-to-market happens, because there is no bar
		// for the day.
		if !e.isTradingDay(cur) {
			continue
		}

		for _, at := range e.slotsOn(cur) {
			e.clock.Set(at)

			// A session's bar is final at its close, so any session
			// that has closed is evaluated before the job runs. A
			// job at the close therefore sees the fills that session
			// produced.
			anchor := e.anchor(at)
			e.lastAnchor = anchor
			e.advanceSessions(anchor)

			e.markToMarket(parent, anchor)
			if err := e.scheduler.FireAt(parent, jc, e.handler, at); err != nil {
				return err
			}

			// The value is taken after the jobs have run, so the
			// trades they made are already in it.
			e.observeEquity(at)
		}
	}

	// A job may open a position in the run's last slot. The pass that
	// marks the positions ran before the job did, so the position it
	// opened has no mark: one last pass marks it at the session's
	// close, which is the best price there is for it.
	e.markUnmarked(parent, e.lastAnchor)
	return nil
}

// observeEquity reports the portfolio's value to the observer.
func (e *Engine) observeEquity(at time.Time) {
	if e.observer == nil {
		return
	}
	e.observer.OnEquity(at, e.portfolio.Value())
}

// anchor returns the session a timestamp belongs to.
func (e *Engine) anchor(at time.Time) time.Time {
	if e.session != nil {
		return e.session.Anchor(at)
	}
	return at
}

// slotsOn returns the distinct slot times for the given day, in
// chronological order.
//
// Slots are resolved per day, so the same job can fire at different
// times on an ordinary day and an early-close day.
func (e *Engine) slotsOn(day time.Time) []time.Time {
	jobs := e.scheduler.Jobs()
	seen := map[int64]struct{}{}
	out := []time.Time{}

	for _, j := range jobs {
		at := j.Time.Resolve(day, e.session)
		key := at.UnixNano()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, at)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Before(out[j])
	})
	return out
}

// advanceRestingOrders evaluates the orders resting at the broker
// against a session's bar.
//
// A session's bar is final at its close, so the engine evaluates it
// as soon as the simulated time passes the close. A limit order that
// did not trigger keeps resting, which is what makes it good-till-
// cancelled.
func (e *Engine) advanceRestingOrders(session time.Time) {
	if e.broker == nil {
		return
	}
	e.broker.AdvanceSession(session)
}

// advanceSessions evaluates every session that has closed but has not
// been evaluated yet.
//
// A session is evaluated once, in order, so an order is never
// evaluated twice against the same bar.
func (e *Engine) advanceSessions(to time.Time) {
	if e.broker == nil || e.session == nil {
		return
	}
	if e.lastSession.IsZero() {
		e.lastSession = e.session.Anchor(e.start)
	}
	for s := e.nextSession(e.lastSession); !s.After(to); s = e.nextSession(s) {
		e.advanceRestingOrders(s)
		e.lastSession = s
	}
}

// nextSession returns the trading day after the given one.
//
// It uses the engine's own trading-day predicate, so a strategy that
// trades on its own schedule - monthly or quarterly - advances to the
// sessions it actually trades on.
func (e *Engine) nextSession(after time.Time) time.Time {
	return calendar.NextTradingDay(e.isTradingDay, after)
}

// markToMarket values every open position at the session's close.
//
// The bars are fetched in one batch. A batch that fails is retried one
// symbol at a time, so that a single symbol the market could not serve
// does not leave every other position at yesterday's mark: a stale mark
// silently understates the portfolio value for the rest of the day.
func (e *Engine) markToMarket(ctx context.Context, date time.Time) {
	// The set is this pass's: it starts empty, so it holds the
	// symbols that are open now and no others.
	e.marked = map[string]bool{}
	e.markPositions(ctx, date, e.portfolio.Positions())
}

// markUnmarked values the open positions that the last mark pass did
// not cover, at the session's close.
//
// A position opened in the run's last slot is one of them: the pass
// that marks the positions ran before the job opened it. The session's
// close is the best price there is for it, and it is the price the
// position was opened at.
func (e *Engine) markUnmarked(ctx context.Context, date time.Time) {
	positions := e.portfolio.Positions()
	unmarked := make([]order.Position, 0, len(positions))
	for _, pos := range positions {
		if !e.marked[pos.Symbol] {
			unmarked = append(unmarked, pos)
		}
	}
	e.markPositions(ctx, date, unmarked)
}

// markPositions values the given positions at the session's close.
func (e *Engine) markPositions(ctx context.Context, date time.Time, positions []order.Position) {
	if len(positions) == 0 {
		return
	}

	symbols := make([]string, 0, len(positions))
	for _, pos := range positions {
		symbols = append(symbols, pos.Symbol)
	}

	bars, err := e.market.BarsBatch(ctx, symbols, 1, date)
	if err != nil {
		e.logger.Warn("mark-to-market batch failed",
			"date", date.Format("2006-01-02"),
			"err", err.Error(),
		)
		bars = e.barsOneByOne(ctx, symbols, date)
	}

	for _, pos := range positions {
		series, ok := bars[pos.Symbol]
		if !ok || len(series) == 0 {
			e.logger.Warn("mark-to-market found no bar",
				"symbol", pos.Symbol,
				"date", date.Format("2006-01-02"),
			)
			continue
		}
		e.portfolio.MarkPrice(pos.Symbol, series[len(series)-1].Close)
		e.observeMark(pos.Symbol, series[len(series)-1].Close)
		e.marked[pos.Symbol] = true
	}
}

// barsOneByOne fetches the latest bar of each symbol in its own
// request. A symbol that fails is warned about and left out, so the
// others are still marked.
func (e *Engine) barsOneByOne(ctx context.Context, symbols []string, date time.Time) map[string][]order.Bar {
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		bars, err := e.market.Bars(ctx, symbol, 1, date)
		if err != nil {
			e.logger.Warn("mark-to-market failed",
				"symbol", symbol,
				"date", date.Format("2006-01-02"),
				"err", err.Error(),
			)
			continue
		}
		out[symbol] = bars
	}
	return out
}

// observeMark reports the price a position is marked at.
//
// It is what an open position is worth at the end of the run, so the
// tear sheet can say how much it would realise.
func (e *Engine) observeMark(symbol string, price float64) {
	if e.observer == nil {
		return
	}
	e.observer.OnMark(symbol, price)
}

func getDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}
