package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/marcuspeh/trading-framework/backtest"
	"github.com/marcuspeh/trading-framework/broker/mock"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/clock"
	tfcontext "github.com/marcuspeh/trading-framework/context"
	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/fills"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/live"
	"github.com/marcuspeh/trading-framework/market"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
	"github.com/marcuspeh/trading-framework/risk"
	"github.com/marcuspeh/trading-framework/tearsheet"
	"github.com/marcuspeh/trading-framework/tracker"
	"github.com/marcuspeh/trading-framework/universe"
)

// resolve wires up the convenience stacks (backtest/live) and validates
// required dependencies.
func (a *App) resolve() error {
	// An option that could not do what it was asked to is reported
	// before anything else: the run would otherwise go ahead without
	// the log file it was told to write.
	if a.logFileErr != nil {
		return a.logFileErr
	}

	if a.backtestCfg != nil && a.liveCfg != nil {
		return errors.New("app: both backtest and live configured (use WithBacktest or WithLive, not both)")
	}
	if a.backtestCfg == nil && a.liveCfg == nil {
		return fmt.Errorf("app: no mode configured (use WithBacktest or WithLive)")
	}

	if err := a.applyCalendar(); err != nil {
		return err
	}

	// A persisted run has to belong to a strategy: the store holds the
	// history of one strategy's runs, and without an id there is no
	// telling whose history it is.
	if a.tearsheetStore != nil && a.strategyID == "" {
		return errors.New("app: a tear sheet store needs a strategy id (use WithStrategyID)")
	}

	if a.backtestCfg != nil {
		return a.resolveBacktest()
	}
	return a.resolveLive()
}

// applyCalendar settles which exchange calendar the framework trades on.
//
// The calendar provider is the exchange's schedule. A strategy's
// WithTradingDayFunc and WithMarketCloseFunc win over it: they replace
// the provider's answers rather than adding to them.
func (a *App) applyCalendar() error {
	base := a.calendarBase
	if base == nil {
		base = a.calendar
	}
	if base == nil {
		return errors.New("app: a calendar provider is required (WithCalendarProvider)")
	}
	cal := base
	// A strategy that trades on days the exchange was closed still needs
	// a session to resolve its slots against. The standard session stands
	// in for the days the provider has no answer for.
	if a.tradingDayOverride != nil {
		cal = calendar.WithSessionFallback(cal)
	}
	if a.marketCloseOverride != nil {
		cal = calendar.WithCloseFunc(cal, a.marketCloseOverride)
	}
	if a.tradingDayOverride != nil {
		cal = calendar.WithTradingDayFunc(cal, a.tradingDayOverride)
	}
	a.calendar = cal
	a.tradingDay = calendar.NewTradingDayFunc(a.calendar)
	return nil
}

func (a *App) resolveBacktest() error {
	cfg := a.backtestCfg
	if cfg.Start.IsZero() || cfg.End.IsZero() {
		return fmt.Errorf("app: backtest: Start and End are required")
	}
	if !cfg.End.After(cfg.Start) {
		return fmt.Errorf("app: backtest: End must be after Start")
	}
	if a.market == nil {
		return fmt.Errorf("app: backtest: market client is required (WithMarketClient)")
	}
	if a.universe == nil {
		return fmt.Errorf("app: backtest: universe client is required (WithUniverseClient)")
	}
	if a.config == nil {
		return fmt.Errorf("app: backtest: config client is required (WithConfigClient)")
	}

	// The fill model reads prices from the same market client the
	// strategy reads them from, so the backtest can never simulate
	// against prices the strategy never saw.
	bars := cfg.BarSource
	if bars == nil {
		provider, ok := a.market.(market.BarProvider)
		if !ok {
			return fmt.Errorf(
				"app: backtest: the market client must implement market.BarProvider " +
					"to be used as the bar source, or supply BacktestConfig.BarSource")
		}
		bars = provider
	}

	// The fill model resolves a bracket whose daily bar reached both
	// protective legs against the session's one-minute bars. A bar
	// source that cannot serve them leaves the stop-loss-first rule in
	// place.
	var minuteBars market.MinuteBarProvider
	if provider, ok := bars.(market.MinuteBarProvider); ok {
		minuteBars = provider
	}

	// The backtest knows the window it runs over, so the market client
	// is told how far ahead to prefetch. A client that can prefetch
	// fills its cache a chunk at a time, and asks the service once per
	// chunk rather than once per session: without this the service is
	// asked for one more bar per symbol per day, which is what makes a
	// long backtest slow.
	if p, ok := a.market.(market.Prefetcher); ok {
		p.SetHorizon(cfg.End)
	}

	// The universe snapshots are prefetched the same way: one range
	// request per chunk rather than one lookup per session.
	if p, ok := a.universe.(universe.Prefetcher); ok {
		p.SetHorizon(cfg.End)
	}

	a.btClock = clock.NewBacktest(clock.StartOfDay(cfg.Start))
	a.clock = a.btClock
	a.portfolio = portfolio.NewBacktest(cfg.StartingCash)

	// One session, shared by the context, the engine and the mock
	// broker, so they cannot disagree about which session a timestamp
	// belongs to.
	a.session = clock.NewSession(a.btClock, a.calendar)

	// The tear sheet collects the run's performance. A backtest is one
	// run, so it is one file - and it is written when the run ends,
	// not rendered again at the end of every simulated day.
	a.tearsheet = tearsheet.NewWriter(a.tearsheetDir, func(time.Time) string {
		return fmt.Sprintf("%sbacktest-%s_to-%s.html", a.filePrefix(),
			cfg.Start.Format("2006-01-02"), cfg.End.Format("2006-01-02"))
	}, a.logger).WriteAtEnd()
	a.tearsheet.Meta(tearsheet.Meta{
		Mode:     "backtest",
		Start:    cfg.Start,
		End:      cfg.End,
		Starting: cfg.StartingCash,
		Currency: a.tearsheetCurrency,
	})
	a.tearsheet.WithStore(a.tearsheetStore, a.runKey("backtest", cfg.Start, cfg.End), tearsheet.Run{
		Strategy: a.strategyID,
		Mode:     "backtest",
		Start:    cfg.Start,
		End:      cfg.End,
		Starting: cfg.StartingCash,
		Currency: a.tearsheetCurrency,
	})

	mockBroker := mock.New(mock.Config{
		Portfolio:          a.portfolio.(*portfolio.Backtest),
		Bars:               bars,
		MinuteBars:         minuteBars,
		Session:            a.session,
		SlippageBps:        cfg.SlippageBps,
		Commission:         cfg.Commission,
		CommissionPerShare: cfg.CommissionPerShare,
		Logger:             a.logger,
		Fills:              a.fillSink(),
	})
	a.btBroker = mockBroker
	exec := execution.NewBroker(mockBroker)
	if a.trackerEnabled() {
		exec.WithOrderSink(order.NewMultiSink(a.trackerAdapter))
	}
	a.executor = exec
	if a.risk == nil {
		a.risk = risk.NewBasic()
	}
	return nil
}

// fillSink returns the sink the run's fills are fanned out to: the
// tearsheet, plus the tracker adapter when one is attached and
// enabled.
func (a *App) fillSink() order.FillSink {
	if a.trackerEnabled() {
		return order.NewMultiSink(a.tearsheet, a.trackerAdapter)
	}
	return a.tearsheet
}

// trackerEnabled reports whether an active tracker adapter is attached.
func (a *App) trackerEnabled() bool {
	return a.trackerAdapter != nil && a.trackerAdapter.Enabled()
}

// startTracker upserts the tracker metadata and seeds positions at run
// start. The wait is bounded so an unreachable tracker never blocks
// trading for long; a failure is logged and fills are dropped until
// the adapter is ready.
func (a *App) startTracker(ctx context.Context, info tracker.RunInfo) {
	if !a.trackerEnabled() {
		return
	}
	a.trackerAdapter.WithRunInfo(info)
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.trackerAdapter.Start(sctx); err != nil {
		a.logger.Warn("tracker start failed", "err", err.Error())
	}
}

// closeTracker drains and closes the tracker adapter at run end.
func (a *App) closeTracker() {
	if a.trackerAdapter == nil {
		return
	}
	if err := a.trackerAdapter.Close(); err != nil {
		a.logger.Warn("tracker close failed", "err", err.Error())
	}
}

// trackerMeta builds the adapter's metadata payload: the run-specific
// extra fields plus a snapshot of the strategy configuration when the
// config client can enumerate its keys.
func (a *App) trackerMeta(extra map[string]any) map[string]any {
	meta := map[string]any{}
	for k, v := range extra {
		meta[k] = v
	}
	if snap := a.configSnapshot(); snap != nil {
		meta["config"] = snap
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

// configSnapshot reads every configured key when the config client
// supports enumerating them.
func (a *App) configSnapshot() map[string]string {
	lister, ok := a.config.(interface{ Keys() []string })
	if !ok {
		return nil
	}
	keys := lister.Keys()
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, err := a.config.Get(k); err == nil {
			out[k] = v
		}
	}
	return out
}

// liveBrokerAccount asks the broker for the account identifier. It is
// optional metadata: a broker that cannot answer yields an empty value
// (and a derived tracker key without the account) rather than failing
// the run; the degrade is logged as a warning.
func (a *App) liveBrokerAccount(ctx context.Context) string {
	if a.liveCfg == nil || a.liveCfg.Broker == nil || ctx.Err() != nil {
		return ""
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	nav, err := a.liveCfg.Broker.GetAccountNAV(qctx)
	if err != nil {
		a.logger.Warn("tracker: broker account unavailable; using derived tracker key",
			"err", err.Error())
		return ""
	}
	if nav == nil {
		a.logger.Warn("tracker: broker account unavailable; using derived tracker key",
			"reason", "empty broker response")
		return ""
	}
	account := strings.TrimSpace(nav.Account)
	if account == "" {
		a.logger.Warn("tracker: broker account unavailable; using derived tracker key",
			"reason", "empty account")
	}
	return account
}

// filePrefix names the strategy in the tear sheet's file name.
//
// It is empty when the strategy has no id, so a strategy that does not
// name itself keeps the plain names.
func (a *App) filePrefix() string {
	if a.strategyID == "" {
		return ""
	}
	return a.strategyID + "-"
}

// runKey says which run of which strategy a tear sheet belongs to.
//
// A backtest is a run over a window, so the window is part of the key
// and the same window can be run again without disturbing the last
// one. A live run is one run of the strategy, so its key is the same
// every time the service starts: that is what lets it find its history
// back.
func (a *App) runKey(mode string, start, end time.Time) string {
	key := a.strategyID + "/" + mode
	if mode == "backtest" {
		key += "/" + start.Format("2006-01-02") + "_" + end.Format("2006-01-02")
	}
	return key
}

func (a *App) resolveLive() error {
	cfg := a.liveCfg
	if cfg.Broker == nil {
		return fmt.Errorf("app: live: broker client is required")
	}
	if a.market == nil {
		return fmt.Errorf("app: live: market client is required (WithMarketClient)")
	}
	if a.universe == nil {
		return fmt.Errorf("app: live: universe client is required (WithUniverseClient)")
	}
	if a.config == nil {
		return fmt.Errorf("app: live: config client is required (WithConfigClient)")
	}

	a.clock = clock.NewReal()
	if cfg.Clock != nil {
		a.clock = cfg.Clock
	}
	a.session = clock.NewSession(a.clock, a.calendar)
	a.portfolio = portfolio.NewLive()

	// The tear sheet collects the run's performance. A live run lasts
	// longer than a day, so it writes one file per trading day.
	a.tearsheet = tearsheet.NewWriter(a.tearsheetDir, func(day time.Time) string {
		return fmt.Sprintf("%slive-%s.html", a.filePrefix(), day.Format("2006-01-02"))
	}, a.logger)
	a.tearsheet.Meta(tearsheet.Meta{
		Mode:     "live",
		Currency: a.tearsheetCurrency,
	})
	// A live run is one run of the strategy, however many times the
	// service restarts: the key says so, and the store keeps the
	// history across the restarts.
	a.tearsheet.WithStore(a.tearsheetStore, a.runKey("live", time.Time{}, time.Time{}), tearsheet.Run{
		Strategy: a.strategyID,
		Mode:     "live",
		Currency: a.tearsheetCurrency,
	})

	// The history of a live run is the strategy's, and the strategy's
	// own: the service loads it back when it starts again. A backtest
	// does not, because a run over a window is self-contained - and
	// because a run of the same window again would otherwise carry
	// the last one's points with it.
	if err := a.tearsheet.Load(context.Background()); err != nil {
		return fmt.Errorf("app: tearsheet history: %w", err)
	}

	// The registry remembers the orders the executor places, so the
	// fills the broker reports later can be named.
	a.fills = fills.NewRegistry().WithSink(a.fillSink())
	exec := execution.NewBroker(cfg.Broker).WithFills(a.fills)
	if a.trackerEnabled() {
		exec.WithOrderSink(order.NewMultiSink(a.trackerAdapter))
	}
	a.executor = exec
	if a.risk == nil {
		a.risk = risk.NewBasic()
	}
	a.liveBroker = cfg.Broker
	return nil
}

func (a *App) runBacktest(parent context.Context) error {
	ctx, err := tfcontext.New(tfcontext.Options{
		Clock:        a.clock,
		Portfolio:    a.portfolio,
		Market:       a.market,
		Universe:     a.universe,
		Config:       a.config,
		Logger:       a.logger,
		IsTradingDay: a.tradingDay,
		Mode:         job.ModeBacktest,
		Broker:       a.executor,
		Session:      a.session,
	})
	if err != nil {
		return fmt.Errorf("app: backtest context: %w", err)
	}

	engine, err := backtest.New(backtest.Config{
		Start:        a.backtestCfg.Start,
		End:          a.backtestCfg.End,
		Market:       a.market,
		Logger:       a.logger,
		Portfolio:    a.portfolio.(*portfolio.Backtest),
		Executor:     a.executor,
		Risk:         a.risk,
		Clock:        a.btClock,
		IsTradingDay: a.tradingDay,
		Session:      a.session,
		Calendar:     a.calendar,
		Broker:       a.btBroker,
		Observer:     a.tearsheet,
	})
	if err != nil {
		return fmt.Errorf("app: backtest engine: %w", err)
	}
	a.btEngine = engine

	for _, j := range a.jobs {
		if err := engine.RegisterJob(j); err != nil {
			return fmt.Errorf("app: register job %q: %w", j.Name, err)
		}
	}

	a.positionClockForWarmup()
	if err := a.runWarmup(ctx); err != nil {
		return fmt.Errorf("app: warmup: %w", err)
	}

	if a.trackerEnabled() {
		ended := a.backtestCfg.End
		a.startTracker(parent, tracker.RunInfo{
			Mode:         "backtest",
			Name:         a.strategyID,
			StrategyName: a.strategyID,
			BaseCurrency: a.tearsheetCurrency,
			StartedAt:    a.backtestCfg.Start,
			EndedAt:      &ended,
			Meta: a.trackerMeta(map[string]any{
				"backtest_range": map[string]string{
					"start": a.backtestCfg.Start.UTC().Format(time.RFC3339),
					"end":   a.backtestCfg.End.UTC().Format(time.RFC3339),
				},
			}),
		})
	}

	a.logger.Info("backtest start",
		"start", a.backtestCfg.Start.Format("2006-01-02"),
		"end", a.backtestCfg.End.Format("2006-01-02"),
	)
	return engine.Run(parent, ctx)
}

// positionClockForWarmup moves the backtest clock to the earliest slot
// of the first trading day.
//
// The bar cache is keyed by the session the bars were fetched for, so
// the warmup has to read the same session the first job will. At
// midnight the anchor would still be the previous session - the
// current one has not closed yet - and the warmed entry would be
// discarded.
//
// The earliest slot is used because the warmup exists for the first
// job: it primes the session that job reads. Later jobs read other
// sessions and fetch them for themselves.
func (a *App) positionClockForWarmup() {
	if a.btClock == nil || len(a.jobs) == 0 {
		return
	}

	day := clock.NYSETime(a.backtestCfg.Start)
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, clock.NYSE)
	for i := 0; i < 14 && !a.tradingDay(day); i++ {
		day = day.AddDate(0, 0, 1)
	}

	earliest := time.Time{}
	for _, j := range a.jobs {
		at := j.Time.Resolve(day, a.session)
		if earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
	}
	if !earliest.IsZero() {
		a.btClock.Set(earliest)
	}
}

// runWarmup prefetches the history each warmup entry asks for and primes
// the Context's bar cache with it, so the first Job of the first day does
// not pay for a cold fetch.
//
// A symbol with a shorter history than was asked for is a warning, not
// a failure: the backtest is still worth running, and the strategy will
// see the same shortfall when it asks for the history itself.
func (a *App) runWarmup(ctx job.Context) error {
	a.mu.Lock()
	entries := make([]warmupEntry, len(a.warmup))
	copy(entries, a.warmup)
	a.mu.Unlock()

	// The entries are fetched in batches of one lookback, so the
	// framework can read them concurrently.
	byLookback := map[int][]string{}
	for _, w := range entries {
		byLookback[w.Lookback] = append(byLookback[w.Lookback], w.Symbol)
	}

	for lookback, symbols := range byLookback {
		bars, err := ctx.Bars(symbols, lookback)
		if err != nil {
			return fmt.Errorf("warmup: %w", err)
		}
		for _, symbol := range symbols {
			got, ok := bars[symbol]
			if !ok {
				// A symbol with a short history, or none at all, is
				// worth warning about but not worth abandoning the
				// backtest over: the strategy will hit the same
				// shortfall when it asks for the history itself.
				a.logger.Warn("warmup has a short history",
					"symbol", symbol,
					"lookback", lookback,
				)
				continue
			}
			a.logger.Info("warmup complete",
				"symbol", symbol,
				"lookback", lookback,
				"bars", len(got),
			)
		}
	}
	return nil
}

func (a *App) runLive(parent context.Context) error {
	ctx, err := tfcontext.New(tfcontext.Options{
		Clock:        a.clock,
		Portfolio:    a.portfolio,
		Market:       a.market,
		Universe:     a.universe,
		Config:       a.config,
		Logger:       a.logger,
		IsTradingDay: a.tradingDay,
		Mode:         job.ModeLive,
		Broker:       a.executor,
		Session:      a.session,
	})
	if err != nil {
		return fmt.Errorf("app: live context: %w", err)
	}

	engine, err := live.New(live.Config{
		Broker:       a.liveBroker,
		Executor:     a.executor,
		Logger:       a.logger,
		Risk:         a.risk,
		Portfolio:    a.portfolio.(*portfolio.Live),
		Clock:        a.clock,
		Session:      a.session,
		Market:       a.market,
		IsTradingDay: a.tradingDay,
		Fills:        a.fills,
		FillWebhook:  a.liveCfg.FillWebhook,
		Observer:     a.tearsheet,
	})
	if err != nil {
		return fmt.Errorf("app: live engine: %w", err)
	}
	a.liveEngine = engine

	for _, j := range a.jobs {
		if err := engine.RegisterJob(j); err != nil {
			return fmt.Errorf("app: register job %q: %w", j.Name, err)
		}
	}

	// The warmup prefetches the history each entry asks for and primes
	// the Context's bar cache with it, so the first job does not pay
	// for a cold fetch.
	//
	// The live clock is anchored to now, so the warmup asks for the
	// history that ends at the session that has closed - the same
	// history the strategy reads. It is a head start, not a different
	// question.
	if err := a.runWarmup(ctx); err != nil {
		return fmt.Errorf("app: warmup: %w", err)
	}

	if a.trackerEnabled() {
		a.startTracker(parent, tracker.RunInfo{
			Mode:          "live",
			Name:          a.strategyID,
			StrategyName:  a.strategyID,
			BrokerAccount: a.liveBrokerAccount(parent),
			BaseCurrency:  a.tearsheetCurrency,
			StartedAt:     a.clock.Now().UTC(),
			Meta:          a.trackerMeta(nil),
		})
	}

	a.logger.Info("live start")
	return engine.Run(parent, ctx)
}
