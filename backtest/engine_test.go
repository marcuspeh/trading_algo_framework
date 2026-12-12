package backtest_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/app"
	"github.com/marcuspeh/trading-framework/backtest"
	"github.com/marcuspeh/trading-framework/broker/mock"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/clock"
	tfcontext "github.com/marcuspeh/trading-framework/context"
	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/logging"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
	"github.com/marcuspeh/trading-framework/tearsheet"
)

// Regression test for the double-clock bug: the backtest engine used to
// create its own BacktestClock, so the Context the strategy received
// stayed frozen on the start date and every order filled against the
// first day's bar.
func TestBacktest_ContextSeesCurrentSimulatedDate(t *testing.T) {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 5, 0, 0, 0, 0, time.UTC)

	var seen []time.Time
	handler := func(ctx job.Context, date time.Time) ([]order.Order, error) {
		seen = append(seen, ctx.Today())
		return nil, nil
	}

	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        start,
			End:          end,
			StartingCash: 10_000,
		}),
		app.WithMarketClient(clients.NewStaticBars(map[string][]order.Bar{})),
		app.WithUniverseClient(clients.NewStaticConstituents(nil)),
		app.WithConfigClient(&noopConfig{}),
	)
	if err := a.RegisterJob(job.Job{Name: "demo", Time: job.Time(16, 0), Handler: handler}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatal(err)
	}

	want := []time.Time{
		time.Date(2024, 1, 2, 0, 0, 0, 0, clock.NYSE),
		time.Date(2024, 1, 3, 0, 0, 0, 0, clock.NYSE),
		time.Date(2024, 1, 4, 0, 0, 0, 0, clock.NYSE),
		time.Date(2024, 1, 5, 0, 0, 0, 0, clock.NYSE),
	}
	if len(seen) != len(want) {
		t.Fatalf("handler ran %d times, want %d", len(seen), len(want))
	}
	for i := range want {
		if !seen[i].Equal(want[i]) {
			t.Fatalf("day %d: ctx.Today()=%v want %v", i, seen[i], want[i])
		}
	}
}

// Regression test: orders must fill against the bar of the day they
// were placed, not the bar of the backtest's start date.
func TestBacktest_OrderFillsAgainstCurrentDayBar(t *testing.T) {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC)

	bars := map[string][]order.Bar{
		"AAPL": {
			{Timestamp: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), Open: 100, High: 100, Low: 100, Close: 100},
			{Timestamp: time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC), Open: 200, High: 200, Low: 200, Close: 200},
			{Timestamp: time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC), Open: 300, High: 300, Low: 300, Close: 300},
		},
	}

	// Cash observed at the start of each day tells us what the previous
	// day's order actually filled at.
	var cashByDay []float64
	handler := func(ctx job.Context, date time.Time) ([]order.Order, error) {
		cashByDay = append(cashByDay, ctx.Cash())
		if date.Day() == 3 {
			return []order.Order{{
				Symbol: "AAPL", Side: order.Buy, Quantity: 1, Type: order.Market,
			}}, nil
		}
		return nil, nil
	}

	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        start,
			End:          end,
			StartingCash: 10_000,
		}),
		app.WithMarketClient(clients.NewStaticBars(bars)),
		app.WithUniverseClient(clients.NewStaticConstituents(nil)),
		app.WithConfigClient(&noopConfig{}),
	)
	if err := a.RegisterJob(job.Job{Name: "demo", Time: job.Time(16, 0), Handler: handler}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatal(err)
	}

	if len(cashByDay) != 3 {
		t.Fatalf("handler ran %d times, want 3", len(cashByDay))
	}
	if cashByDay[0] != 10_000 {
		t.Fatalf("day 1 cash=%f want 10000", cashByDay[0])
	}
	// The order placed on Jan 3 must fill at 200 (the Jan 3 close), so
	// cash on Jan 4 is 10000 - 200 = 9800. Before the fix it filled at
	// 100, the Jan 2 close.
	if cashByDay[2] != 9_800 {
		t.Fatalf("day 3 cash=%f want 9800 (fill at Jan 3 close of 200)", cashByDay[2])
	}
}

type noopConfig struct{}

func (noopConfig) Get(string) (string, error) { return "", job.ErrNotFound }

// A cancelled backtest says so. Its tear sheet holds the part of the
// run that happened, and a caller must not read that as the whole run.
func TestBacktest_CancelledRunReportsItself(t *testing.T) {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 5, 0, 0, 0, 0, time.UTC)

	var ran int
	handler := func(job.Context, time.Time) ([]order.Order, error) {
		ran++
		return nil, nil
	}

	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        start,
			End:          end,
			StartingCash: 10_000,
		}),
		app.WithMarketClient(clients.NewStaticBars(map[string][]order.Bar{})),
		app.WithUniverseClient(clients.NewStaticConstituents(nil)),
		app.WithConfigClient(&noopConfig{}),
	)
	if err := a.RegisterJob(job.Job{Name: "demo", Time: job.Time(16, 0), Handler: handler}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.RunContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if ran != 0 {
		t.Fatalf("the handler ran %d times after the run was cancelled", ran)
	}
}

// batchFailsMarket serves one symbol at a time and fails every batch,
// as a market client does when a group of a batch cannot be fetched.
type batchFailsMarket struct{ bars *clients.StaticBars }

func (m batchFailsMarket) Bars(ctx context.Context, symbol string, lookback int, asOf time.Time) ([]order.Bar, error) {
	return m.bars.Bars(ctx, symbol, lookback, asOf)
}

func (m batchFailsMarket) BarsBatch(context.Context, []string, int, time.Time) (map[string][]order.Bar, error) {
	return nil, errors.New("batch failed")
}

func (m batchFailsMarket) Bar(symbol string, date time.Time) (order.Bar, bool) {
	return m.bars.Bar(symbol, date)
}

// A batch that fails must not leave every position at yesterday's
// mark: the positions are marked one symbol at a time instead, so a
// stale mark does not silently understate the portfolio for the day.
func TestBacktest_ABatchFailureStillMarksThePositions(t *testing.T) {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)

	bars := map[string][]order.Bar{
		"AAPL": {
			{Timestamp: start, Open: 100, High: 100, Low: 100, Close: 100},
			{Timestamp: end, Open: 110, High: 110, Low: 110, Close: 110},
		},
	}

	var valueOnDay2 float64
	handler := func(ctx job.Context, date time.Time) ([]order.Order, error) {
		if date.Day() == 2 {
			return []order.Order{{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market}}, nil
		}
		valueOnDay2 = ctx.PortfolioValue()
		return nil, nil
	}

	a := app.NewApp(
		app.WithCalendarProvider(published.New()),
		app.WithBacktest(app.BacktestConfig{
			Start:        start,
			End:          end,
			StartingCash: 10_000,
		}),
		app.WithMarketClient(batchFailsMarket{bars: clients.NewStaticBars(bars)}),
		app.WithUniverseClient(clients.NewStaticConstituents(nil)),
		app.WithConfigClient(&noopConfig{}),
	)
	if err := a.RegisterJob(job.Job{Name: "demo", Time: job.Time(16, 0), Handler: handler}); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(); err != nil {
		t.Fatal(err)
	}

	// Ten shares bought at 100 and marked at 110: 10_100. A position
	// left at yesterday's mark would still read 10_000.
	if valueOnDay2 != 10_100 {
		t.Fatalf("portfolio value=%f want 10100", valueOnDay2)
	}
}

// Regression test: a position opened in the run's last slot must carry
// a mark. The pass that marks the positions ran before the job opened
// it, so the tear sheet used to show the position without a mark - a
// dash where its price and its unrealized profit belong.
func TestBacktest_MarksAPositionOpenedInTheLastSlot(t *testing.T) {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)

	bars := clients.NewStaticBars(map[string][]order.Bar{
		"AAPL": {
			{Timestamp: start, Open: 100, High: 100, Low: 100, Close: 100},
			{Timestamp: end, Open: 110, High: 110, Low: 110, Close: 110},
		},
	})

	// The job opens the position in the run's last slot: the mark that
	// would have covered it ran before the job did.
	handler := func(_ job.Context, date time.Time) ([]order.Order, error) {
		if date.Day() == 3 {
			return []order.Order{{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market}}, nil
		}
		return nil, nil
	}

	report := runBacktest(t, bars, start, end, handler)

	if len(report.OpenPositions) != 1 {
		t.Fatalf("the run holds %d positions, want 1", len(report.OpenPositions))
	}
	pos := report.OpenPositions[0]
	if !pos.HasMark {
		t.Error("the position opened in the last slot carries no mark")
	}
	if pos.MarkPrice != 110 {
		t.Errorf("mark price = %v, want 110", pos.MarkPrice)
	}
	// The position was opened at the close, so it is worth what it
	// cost.
	if pos.Unrealized != 0 {
		t.Errorf("unrealized = %v, want 0", pos.Unrealized)
	}

	var page strings.Builder
	if err := tearsheet.Render(&page, report); err != nil {
		t.Fatal(err)
	}
	row := openPositionRow(t, page.String(), "AAPL")
	if strings.Contains(row, "—") {
		t.Errorf("the open position is shown without a mark: %s", row)
	}
}

// Regression test: a position reopened in the run's last slot must
// carry the last session's close. The run marked the symbol before it
// closed the position, and that mark is stale: the position the run
// ends with was opened after it.
func TestBacktest_MarksAReopenedPositionInTheLastSlot(t *testing.T) {
	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	middle := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 4, 0, 0, 0, 0, time.UTC)

	bars := clients.NewStaticBars(map[string][]order.Bar{
		"AAPL": {
			{Timestamp: start, Open: 100, High: 100, Low: 100, Close: 100},
			{Timestamp: middle, Open: 110, High: 110, Low: 110, Close: 110},
			{Timestamp: end, Open: 120, High: 120, Low: 120, Close: 120},
		},
	})

	// The position is opened on the first day, closed on the second and
	// opened again in the run's last slot.
	handler := func(_ job.Context, date time.Time) ([]order.Order, error) {
		switch date.Day() {
		case 2:
			return []order.Order{{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market}}, nil
		case 3:
			return []order.Order{{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Type: order.Market}}, nil
		case 4:
			return []order.Order{{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Type: order.Market}}, nil
		}
		return nil, nil
	}

	report := runBacktest(t, bars, start, end, handler)

	if len(report.OpenPositions) != 1 {
		t.Fatalf("the run holds %d positions, want 1", len(report.OpenPositions))
	}
	pos := report.OpenPositions[0]
	if !pos.HasMark {
		t.Error("the position reopened in the last slot carries no mark")
	}
	// The mark is the last session's close, not the price the symbol
	// was marked at before it was closed.
	if pos.MarkPrice != 120 {
		t.Errorf("mark price = %v, want 120", pos.MarkPrice)
	}
	if pos.Unrealized != 0 {
		t.Errorf("unrealized = %v, want 0", pos.Unrealized)
	}

	var page strings.Builder
	if err := tearsheet.Render(&page, report); err != nil {
		t.Fatal(err)
	}
	row := openPositionRow(t, page.String(), "AAPL")
	if strings.Contains(row, "—") {
		t.Errorf("the open position is shown without a mark: %s", row)
	}
}

// runBacktest runs a backtest over the given bars and returns the
// report the tear sheet recorder collected.
//
// The recorder is the engine's observer, so the report is what the
// tear sheet of the run would show.
func runBacktest(t *testing.T, bars *clients.StaticBars, start, end time.Time, handler job.Handler) tearsheet.Report {
	t.Helper()

	clk := clock.NewBacktest(start)
	session := clock.NewSession(clk, published.New())
	pf := portfolio.NewBacktest(10_000)
	rec := tearsheet.NewRecorder()
	m := mock.New(mock.Config{
		Portfolio: pf,
		Bars:      bars,
		Session:   session,
		Fills:     rec,
	})

	engine, err := backtest.New(backtest.Config{
		Start:     start,
		End:       end,
		Market:    bars,
		Logger:    logging.Nop(),
		Portfolio: pf,
		Executor:  execution.NewBroker(m),
		Clock:     clk,
		Session:   session,
		Broker:    m,
		Observer:  rec,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.RegisterJob(job.Job{Name: "demo", Time: job.Time(16, 0), Handler: handler}); err != nil {
		t.Fatal(err)
	}

	jc, err := tfcontext.New(tfcontext.Options{
		Clock:     clk,
		Portfolio: pf,
		Market:    bars,
		Universe:  clients.NewStaticConstituents(nil),
		Config:    &noopConfig{},
		Logger:    logging.Nop(),
		Session:   session,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(context.Background(), jc); err != nil {
		t.Fatal(err)
	}

	return rec.Report(tearsheet.Meta{
		Mode:     "backtest",
		Start:    start,
		End:      end,
		Starting: 10_000,
		Currency: "USD",
	})
}

// openPositionRow returns the row of the open positions table that
// holds the given symbol.
func openPositionRow(t *testing.T, page, symbol string) string {
	t.Helper()

	cell := "<td>" + symbol + "</td>"
	idx := strings.Index(page, cell)
	if idx < 0 {
		t.Fatalf("the page holds no row for %s", symbol)
	}
	end := strings.Index(page[idx:], "</tr>")
	if end < 0 {
		t.Fatalf("the row for %s is never closed", symbol)
	}
	return page[idx : idx+end]
}
