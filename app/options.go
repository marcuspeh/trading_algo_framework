// Package app is the framework's top-level wiring layer. Strategy code
// constructs an App via NewApp + functional options, registers Jobs, and
// calls Run.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/marcuspeh/trading-framework/backtest"
	"github.com/marcuspeh/trading-framework/broker/mock"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/fills"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/live"
	"github.com/marcuspeh/trading-framework/logging"
	"github.com/marcuspeh/trading-framework/market"
	"github.com/marcuspeh/trading-framework/portfolio"
	"github.com/marcuspeh/trading-framework/risk"
	"github.com/marcuspeh/trading-framework/tearsheet"
	"github.com/marcuspeh/trading-framework/tracker"
	"github.com/marcuspeh/trading-framework/universe"
)

// MarketClient is the framework's market-data interface.
type MarketClient = market.Client

// RiskManager validates orders returned by Jobs before they reach the
// Executor. Strategies may swap it for custom logic.
type RiskManager = risk.Manager

// App is the top-level entry point used by strategy code.
type App struct {
	mu sync.Mutex

	clock     clock.Clock
	btClock   *clock.BacktestClock
	session   *clock.Session
	executor  execution.Executor
	portfolio portfolio.Portfolio
	risk      RiskManager
	market    MarketClient
	universe  universe.Client
	config    job.Config
	logger    job.Logger
	calendar  calendar.Provider

	// calendarBase is the provider the App was built with, before any
	// trading-day or close overrides are layered on in resolve(). It is
	// kept so a second resolve does not wrap the overrides twice.
	calendarBase calendar.Provider

	// tradingDay is the effective trading-day predicate, derived from
	// the calendar in resolve(). tradingDayOverride and
	// marketCloseOverride are the strategy's replacements for the
	// calendar's answers.
	tradingDay          portfolio.TradingDayFunc
	tradingDayOverride  portfolio.TradingDayFunc
	marketCloseOverride func(time.Time) time.Time

	// Convenience configs. If set, Run() wires the matching stack.
	backtestCfg *BacktestConfig
	liveCfg     *LiveConfig

	// Engines, populated after resolve(). Exposed for inspection in tests.
	btEngine   *backtestEngine
	liveEngine *liveEngine

	// liveBroker is the broker used by the live stack.
	liveBroker execution.Client

	// btBroker is the simulated broker used by the backtest stack.
	btBroker *mock.Mock

	// fills remembers the orders the live executor places, so the
	// fills the broker reports later can be named.
	fills *fills.Registry

	// tearsheet collects the run's performance and writes it out.
	tearsheet *tearsheet.Writer

	// tearsheetDir is where the tear sheets are written, and
	// tearsheetCurrency is what their amounts are in.
	tearsheetDir      string
	tearsheetCurrency string

	// strategyID identifies the strategy this App runs. It names the
	// tear sheets and tells the store whose history this is.
	strategyID string

	// tearsheetStore keeps the run's history, so it outlives the
	// process that recorded it.
	tearsheetStore tearsheet.Store

	// trackerAdapter, when enabled, receives orders and fills alongside
	// the run's existing sinks and pushes them to the trade tracker.
	trackerAdapter *tracker.Adapter

	// logFileErr is why the log file could not be opened. Run returns
	// it: an Option cannot.
	logFileErr error

	// logCloser is the logger the App created itself, as opposed to
	// one a caller supplied. Only a logger the App opened is closed
	// when the run ends: a caller's logger is the caller's to close.
	logCloser io.Closer

	jobs   []job.Job
	warmup []warmupEntry
}

type backtestEngine = backtest.Engine
type liveEngine = live.Engine

type warmupEntry struct {
	Symbol   string
	Lookback int
}

// Option configures the App.
type Option func(*App)

func WithRiskManager(r RiskManager) Option { return func(a *App) { a.risk = r } }

// WithMarketCloseFunc replaces the exchange calendar's session close.
//
// It takes the close of the session on a date and returns the time of
// it. The default is the calendar's own answer: 16:00 ET, or 13:00 ET
// on an early-close day.
//
// The escape hatch is for a house view of the schedule that differs
// from the published one - an exchange that closes at a different
// hour, or a data vendor whose early closes are not the exchange's.
// The function is called for every date the framework resolves a
// session for, so it should be cheap and must be pure.
//
// Passing nil restores the calendar's answer.
func WithMarketCloseFunc(fn func(date time.Time) time.Time) Option {
	return func(a *App) { a.marketCloseOverride = fn }
}

// WithCalendarProvider sets the exchange calendar the framework trades
// on.
//
// The provider answers whether the exchange traded on a date and when
// the session opened and closed. It is required: a provider backed by
// the market-data-service - calendar.NewService - keeps the framework
// on the exchange's published schedule.
//
// A provider that cannot answer is fatal: the framework raises a
// *calendar.ProviderError and Run returns it as an error. Trading on a
// schedule it could not confirm is worse than not trading.
//
// WithTradingDayFunc and WithMarketCloseFunc win over the provider, so
// a strategy that overrides one of them keeps its override.
func WithCalendarProvider(p calendar.Provider) Option {
	return func(a *App) {
		a.calendar = p
		a.calendarBase = p
	}
}
func WithMarketClient(m MarketClient) Option      { return func(a *App) { a.market = m } }
func WithUniverseClient(u universe.Client) Option { return func(a *App) { a.universe = u } }
func WithConfigClient(c job.Config) Option        { return func(a *App) { a.config = c } }
func WithLogger(l job.Logger) Option              { return func(a *App) { a.logger = l } }

// WithTradingDayFunc replaces the exchange calendar's trading days.
//
// It takes a date and reports whether the strategy trades on it. The
// default is the calendar's own answer.
//
// The escape hatch is for a strategy that trades on a different
// exchange's days, or on a schedule of its own. On the days it names
// that the exchange was closed, the standard session - 09:30 to 16:00
// ET - stands in, so a close-relative slot still resolves.
//
// The function is called for every date the framework resolves a
// session for, so it should be cheap and must be pure.
//
// Passing nil restores the calendar's answer.
func WithTradingDayFunc(f portfolio.TradingDayFunc) Option {
	return func(a *App) { a.tradingDayOverride = f }
}

// WithStdoutLogger writes log lines to stdout.
func WithStdoutLogger() Option {
	return func(a *App) { a.logger = logging.NewTextLogger(os.Stdout) }
}

// WithStderrLogger writes log lines to stderr.
func WithStderrLogger() Option {
	return func(a *App) { a.logger = logging.NewTextLogger(os.Stderr) }
}

// WithTearsheetDir sets the directory the tear sheets are written to.
//
// The default is "tearsheets", relative to the working directory. A
// backtest writes one file for the run; a live run writes one file per
// trading day.
func WithTearsheetDir(dir string) Option {
	return func(a *App) { a.tearsheetDir = dir }
}

// WithTearsheetCurrency sets the currency the tear sheet's amounts are
// written in.
//
// The default is USD. The framework does not know the account's
// currency - a backtest is given a starting cash, not a currency - so
// it says this one.
func WithTearsheetCurrency(cur string) Option {
	return func(a *App) { a.tearsheetCurrency = cur }
}

// WithStrategyID names the strategy the App runs.
//
// The identifier is what tells one strategy's tear sheets and history
// from another's: it prefixes the file names and it says whose
// history a store holds.
//
// It is required when a tear sheet store is set, because a run that
// is persisted has to belong to a strategy.
func WithStrategyID(id string) Option {
	return func(a *App) { a.strategyID = id }
}

// WithTearsheetStore keeps the run's history in a store.
//
// The store is what makes the history outlive the process: a live
// service that restarts loads its history back and carries on where
// it left off, instead of starting its tear sheet from nothing.
//
// It needs a strategy id, so the history of one strategy is never
// read as the history of another.
func WithTearsheetStore(store tearsheet.Store) Option {
	return func(a *App) { a.tearsheetStore = store }
}

// WithTracker attaches a trade tracker adapter.
//
// The adapter is fanned out alongside the run's existing sinks (the
// tearsheet and, in live mode, the fills registry) and receives every
// submitted order as an intent. At run start the App upserts the
// tracker metadata and seeds open positions; at run end it drains and
// closes the adapter.
//
// Passing nil, or an adapter whose TRACKER_URL is empty (disabled), is
// a no-op: no sinks are wrapped and no network calls are made.
//
// Backtests derive a unique tracker key per run unless the adapter's
// RunID or TrackerKey is set explicitly; set one to replay a backtest
// against the same tracker.
func WithTracker(adapter *tracker.Adapter) Option {
	return func(a *App) { a.trackerAdapter = adapter }
}

// WithLogFile creates a TXT-file logger.
//
// A path that cannot be opened fails the run rather than quietly
// replacing the logger with one that discards everything: a caller that
// asked for a log file gets the error instead of no logs.
//
// The App opened the file, so the App closes it when the run ends. A
// logger the caller supplies through WithLogger is the caller's to
// close, and is left open.
func WithLogFile(path string) Option {
	return func(a *App) {
		l, err := logging.NewFileLogger(path)
		if err != nil {
			a.logFileErr = fmt.Errorf("app: log file: %w", err)
			return
		}
		// A second WithLogFile replaces the first: the file the App
		// opened for the first is released here, so it does not leak.
		if a.logCloser != nil {
			_ = a.logCloser.Close()
		}
		a.logger = l
		a.logCloser = l
	}
}

// BacktestConfig is a convenience: when set, the App wires up the
// backtest stack (BacktestClock, BacktestScheduler, BacktestExecutor,
// BacktestPortfolio).
type BacktestConfig struct {
	Start        time.Time
	End          time.Time
	StartingCash float64
	BarSource    execution.BarProvider

	// SlippageBps is the adverse price movement applied to every
	// simulated fill, in basis points (1 bp = 0.01%). Zero means
	// frictionless fills.
	SlippageBps float64

	// Commission is charged per fill, in account currency.
	Commission float64

	// CommissionPerShare is charged per unit of quantity.
	CommissionPerShare float64
}

// WithBacktest configures the App for backtest mode and wires up the
// backtest stack.
func WithBacktest(cfg BacktestConfig) Option {
	return func(a *App) { a.backtestCfg = &cfg }
}

// LiveConfig is a convenience: when set, the App wires up the live stack
// (RealClock, RealScheduler, LiveExecutor, LivePortfolio, Reconciler).
type LiveConfig struct {
	Broker execution.Client

	// Clock is the clock the live stack reads the time from. It is
	// optional: a live run reads the wall clock. A run that supplies
	// one runs against that clock's time, which is how the live stack
	// can be exercised without waiting for the market.
	Clock clock.Clock

	// FillWebhook is the address the broker's fill reports arrive on,
	// e.g. "127.0.0.1:8000". It is empty when the run does not listen
	// for them.
	//
	// The broker's webhook URL has to point at it: the proxy posts to
	// {WEBHOOK_URL}/fills, and the proxy's default webhook URL is
	// http://127.0.0.1:8000/webhook.
	FillWebhook string
}

// WithLive configures the App for live mode and wires up the live stack.
func WithLive(cfg LiveConfig) Option {
	return func(a *App) { a.liveCfg = &cfg }
}

// NewApp constructs an App with the supplied options.
func NewApp(opts ...Option) *App {
	a := &App{
		logger:            logging.Nop(),
		tearsheetDir:      "tearsheets",
		tearsheetCurrency: "USD",
	}
	for _, opt := range opts {
		opt(a)
	}
	if a.logger == nil {
		a.logger = logging.Nop()
	}
	return a
}

// RegisterJob queues a Job. Jobs are forwarded to the engine's scheduler
// when Run() builds the stack.
func (a *App) RegisterJob(j job.Job) error {
	if err := j.Validate(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, existing := range a.jobs {
		if existing.Name == j.Name {
			return fmt.Errorf("app: duplicate job name %q", j.Name)
		}
	}
	a.jobs = append(a.jobs, j)
	return nil
}

// AddWarmup records a (symbol, lookback) pair to be fetched before jobs run.
func (a *App) AddWarmup(symbol string, lookback int) error {
	if symbol == "" {
		return errors.New("app: warmup symbol is required")
	}
	if lookback <= 0 {
		return errors.New("app: warmup lookback must be > 0")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.warmup = append(a.warmup, warmupEntry{Symbol: symbol, Lookback: lookback})
	return nil
}

// Run executes the configured mode (backtest or live).
func (a *App) Run() error {
	return a.RunContext(context.Background())
}

// RunContext runs the app until the context is cancelled.
//
// A live run blocks until its context is done, so a caller that wants
// to stop a trading session - or a test that wants to drive one - needs
// a context it can cancel.
//
// A run that was cancelled returns the context's error. Its tear sheet
// holds the part of the run that happened, and the caller can tell it
// from a run that finished.
//
// A calendar provider that cannot answer is fatal: the run fails with
// the provider's error rather than trading on an unconfirmed schedule.
func (a *App) RunContext(ctx context.Context) (err error) {
	// The log file the App opened is closed when the run ends, on the
	// error path as well as the successful one.
	defer a.closeLogger()

	defer func() {
		r := recover()
		if r == nil {
			return
		}
		perr, ok := r.(*calendar.ProviderError)
		if !ok {
			panic(r)
		}
		err = fmt.Errorf("app: %w", perr)
	}()

	// The tracker queue is drained when the run ends, on the error path
	// as well as the successful one - including an early resolve
	// failure, which must not leak an enabled adapter's SDK worker.
	defer a.closeTracker()

	if err := a.resolve(); err != nil {
		return err
	}

	switch {
	case a.backtestCfg != nil:
		err = a.runBacktest(ctx)
	case a.liveCfg != nil:
		err = a.runLive(ctx)
	default:
		return errors.New("app: configure WithBacktest or WithLive")
	}

	// The run is over, so the tear sheet is written out. A tear sheet
	// that cannot be written is worth a warning, not a failed run: the
	// trading is what matters, and it already happened.
	if a.tearsheet != nil {
		if werr := a.tearsheet.Flush(); werr != nil {
			a.logger.Warn("tearsheet not written", "err", werr.Error())
		}
	}
	return err
}

// closeLogger closes the logger the App opened itself.
//
// A logger the caller supplied is the caller's to close, so it is left
// alone: only the file the App opened is released here.
func (a *App) closeLogger() {
	if a.logCloser == nil {
		return
	}
	c := a.logCloser
	a.logCloser = nil
	_ = c.Close()
}
