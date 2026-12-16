package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/app"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/order"
)

type fakeMarket struct{}

func (fakeMarket) Bars(_ context.Context, _ string, _ int, _ time.Time) ([]order.Bar, error) {
	return nil, nil
}

func (fakeMarket) BarsBatch(_ context.Context, symbols []string, _ int, _ time.Time) (map[string][]order.Bar, error) {
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		out[symbol] = nil
	}
	return out, nil
}

type fakeUniverse struct{}

func (fakeUniverse) Constituents(_ context.Context, _ string, _ time.Time) ([]string, error) {
	return nil, nil
}

type fakeConfig struct{}

func (fakeConfig) Get(string) (string, error) { return "", nil }

type fakeBars struct{}

func (fakeBars) Bar(string, time.Time) (order.Bar, bool) { return order.Bar{}, false }

func noopJob(_ job.Context, _ time.Time) ([]order.Order, error) { return nil, nil }

func TestNewApp_NoConfigErrors(t *testing.T) {
	a := app.NewApp(app.WithCalendarProvider(published.New()))
	a.RegisterJob(job.Job{Name: "x", Time: job.Time(9, 0), Handler: noopJob})
	if err := a.Run(); err == nil {
		t.Fatal("expected error for missing config")
	}
}

// Configuring both modes is a mistake rather than a preference: the
// run must not silently pick backtest.
func TestApp_RejectsBothBacktestAndLive(t *testing.T) {
	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
			BarSource:    fakeBars{},
		}),
		app.WithLive(app.LiveConfig{}),
		app.WithMarketClient(fakeMarket{}),
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(fakeConfig{}),
		app.WithTearsheetDir(t.TempDir()),
	)
	if err := a.Run(); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("err=%v want an error for configuring both modes", err)
	}
}

func TestApp_BacktestEndToEnd(t *testing.T) {
	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
			BarSource:    fakeBars{},
		}),
		app.WithMarketClient(fakeMarket{}),
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(fakeConfig{}),
		app.WithTearsheetDir(t.TempDir()),
	)
	if err := a.RegisterJob(job.Job{
		Name: "demo", Time: job.Time(16, 0), Handler: noopJob,
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatalf("run: %v", err)
	}
}

// prefetchingMarket is a market client that can be told how far ahead
// to prefetch.
type prefetchingMarket struct {
	fakeMarket
	horizon time.Time
}

func (m *prefetchingMarket) Bar(string, time.Time) (order.Bar, bool) {
	return order.Bar{}, false
}

func (m *prefetchingMarket) SetHorizon(end time.Time) { m.horizon = end }

// The backtest tells the market client how far ahead to prefetch.
//
// A client that can prefetch fills its cache a chunk at a time, so the
// service is asked once per chunk of history rather than once per
// session - which is what makes a long backtest bearable.
func TestApp_BacktestTellsTheMarketHowFarToPrefetch(t *testing.T) {
	mkt := &prefetchingMarket{}
	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
			BarSource:    fakeBars{},
		}),
		app.WithMarketClient(mkt),
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(fakeConfig{}),
		app.WithTearsheetDir(t.TempDir()),
	)
	if err := a.RegisterJob(job.Job{
		Name: "demo", Time: job.Time(16, 0), Handler: noopJob,
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatalf("run: %v", err)
	}
	want := time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC)
	if !mkt.horizon.Equal(want) {
		t.Errorf("horizon=%v want %v", mkt.horizon, want)
	}
}

func TestApp_LiveRequiresBroker(t *testing.T) {
	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithLive(app.LiveConfig{}),
		app.WithMarketClient(fakeMarket{}),
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(fakeConfig{}),
		app.WithTearsheetDir(t.TempDir()),
	)
	a.RegisterJob(job.Job{Name: "x", Time: job.Time(9, 0), Handler: noopJob})
	if err := a.Run(); err == nil {
		t.Fatal("expected error for missing broker")
	}
}

func TestApp_RegisterJobRejectsBadJob(t *testing.T) {
	a := app.NewApp(app.WithCalendarProvider(published.New()))
	if err := a.RegisterJob(job.Job{}); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestApp_RegisterJobRejectsDuplicateName(t *testing.T) {
	a := app.NewApp(app.WithCalendarProvider(published.New()))
	if err := a.RegisterJob(job.Job{Name: "x", Time: job.Time(9, 0), Handler: noopJob}); err != nil {
		t.Fatal(err)
	}
	if err := a.RegisterJob(job.Job{Name: "x", Time: job.Time(16, 0), Handler: noopJob}); err == nil {
		t.Fatal("expected error for duplicate job name")
	}
}

func TestApp_AddWarmupValidates(t *testing.T) {
	a := app.NewApp(app.WithCalendarProvider(published.New()))
	if err := a.AddWarmup("", 10); err == nil {
		t.Fatal("expected error for empty symbol")
	}
	if err := a.AddWarmup("AAPL", 0); err == nil {
		t.Fatal("expected error for non-positive lookback")
	}
}

// TestApp_BacktestContextReportsBacktestMode verifies the Mode() method
// that the README documents.
func TestApp_BacktestContextReportsBacktestMode(t *testing.T) {
	var got job.Mode
	handler := func(ctx job.Context, _ time.Time) ([]order.Order, error) {
		got = ctx.Mode()
		return nil, nil
	}

	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
			BarSource:    fakeBars{},
		}),
		app.WithMarketClient(fakeMarket{}),
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(fakeConfig{}),
		app.WithTearsheetDir(t.TempDir()),
	)
	if err := a.RegisterJob(job.Job{Name: "demo", Time: job.Time(16, 0), Handler: handler}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatal(err)
	}
	if got != job.ModeBacktest {
		t.Fatalf("Mode()=%q want %q", got, job.ModeBacktest)
	}
}

// TestApp_WarmupFetchesHistory verifies AddWarmup actually pulls data
// rather than silently recording it.
func TestApp_WarmupFetchesHistory(t *testing.T) {
	mkt := &countingMarket{}
	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			End:          time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC),
			StartingCash: 10_000,
			BarSource:    fakeBars{},
		}),
		app.WithMarketClient(mkt),
		app.WithUniverseClient(fakeUniverse{}),
		app.WithConfigClient(fakeConfig{}),
		app.WithTearsheetDir(t.TempDir()),
	)
	if err := a.AddWarmup("AAPL", 20); err != nil {
		t.Fatal(err)
	}
	if err := a.RegisterJob(job.Job{Name: "demo", Time: job.Time(16, 0), Handler: noopJob}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatal(err)
	}
	if mkt.calls == 0 {
		t.Fatal("expected warmup to fetch bars")
	}
}

type countingMarket struct {
	calls int
}

func (c *countingMarket) Bars(_ context.Context, _ string, _ int, _ time.Time) ([]order.Bar, error) {
	c.calls++
	return []order.Bar{
		{Timestamp: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), Close: 100},
	}, nil
}

func (c *countingMarket) BarsBatch(ctx context.Context, symbols []string, lookback int, asOf time.Time) (map[string][]order.Bar, error) {
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		bars, err := c.Bars(ctx, symbol, lookback, asOf)
		if err != nil {
			continue
		}
		out[symbol] = bars
	}
	return out, nil
}

// A log file that cannot be opened fails the run: a caller that asked
// for a log file gets the error, not a logger that discards everything.
func TestApp_LogFileThatCannotBeOpenedFailsTheRun(t *testing.T) {
	// A directory cannot be opened for writing.
	a := app.NewApp(
		app.WithLogFile(t.TempDir()),
		app.WithCalendarProvider(published.New()),
	)
	err := a.Run()
	if err == nil {
		t.Fatal("expected an error for a log file that cannot be opened")
	}
	if !strings.Contains(err.Error(), "log file") {
		t.Fatalf("run: %v", err)
	}
}
