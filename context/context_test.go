package context_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clock"
	tfcontext "github.com/marcuspeh/trading-framework/context"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/order"
)

type fakeMarket struct {
	asOf time.Time
	bars []order.Bar
}

func (f *fakeMarket) Bars(_ context.Context, _ string, _ int, asOf time.Time) ([]order.Bar, error) {
	f.asOf = asOf
	return f.bars, nil
}

func (f *fakeMarket) BarsBatch(ctx context.Context, symbols []string, lookback int, asOf time.Time) (map[string][]order.Bar, error) {
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		bars, err := f.Bars(ctx, symbol, lookback, asOf)
		if err != nil {
			continue
		}
		out[symbol] = bars
	}
	return out, nil
}

type fakeUniverse struct {
	asOf time.Time
}

func (f *fakeUniverse) Constituents(_ context.Context, etf string, asOf time.Time) ([]string, error) {
	f.asOf = asOf
	return []string{"AAPL", "MSFT"}, nil
}

type fakePortfolio struct{}

func (fakePortfolio) Cash() float64                  { return 1000 }
func (fakePortfolio) CashKnown() bool                { return true }
func (fakePortfolio) Position(string) order.Position { return order.Position{} }
func (fakePortfolio) Positions() []order.Position    { return nil }
func (fakePortfolio) Value() float64                 { return 1000 }

type fakeConfig struct{}

func (fakeConfig) Get(string) (string, error) { return "", nil }

func newCtx(t *testing.T, mkt *fakeMarket, uni *fakeUniverse, today time.Time) (interface {
	Today() time.Time
	Now() time.Time
	Bars([]string, int) (map[string][]order.Bar, error)
	Constituents(string) ([]string, error)
	IsTradingDay(time.Time) bool
}, error) {
	t.Helper()
	clk := &backtestClock{t: today}
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:     published.New(),
		Clock:        clk,
		Portfolio:    fakePortfolio{},
		Market:       mkt,
		Universe:     uni,
		Config:       fakeConfig{},
		Logger:       nopLogger{},
		IsTradingDay: published.TradingDay,
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

type backtestClock struct{ t time.Time }

func (b *backtestClock) Now() time.Time { return b.t }
func (b *backtestClock) Today() time.Time {
	return time.Date(b.t.Year(), b.t.Month(), b.t.Day(), 0, 0, 0, 0, b.t.Location())
}

type nopLogger struct{}

func (nopLogger) Info(string, ...any)  {}
func (nopLogger) Warn(string, ...any)  {}
func (nopLogger) Error(string, ...any) {}

func TestContext_TodayAndNowFromClock(t *testing.T) {
	today := time.Date(2024, 1, 2, 14, 30, 0, 0, time.UTC)
	c, err := newCtx(t, &fakeMarket{}, &fakeUniverse{}, today)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Today(); !got.Equal(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Today()=%v", got)
	}
	if got := c.Now(); !got.Equal(today) {
		t.Fatalf("Now()=%v", got)
	}
}

// Bars resolve their date through the session anchor, not the clock's
// date. A job that fires before the close reads the previous session,
// because the current one has not happened yet.
func TestContext_BarsUsesTheSessionAnchor(t *testing.T) {
	// 14:30 ET on 2024-01-02 - before the close, so the anchor is the
	// previous session. 2024-01-01 was New Year's Day, so the previous
	// session is Friday 2023-12-29.
	now := time.Date(2024, 1, 2, 14, 30, 0, 0, clock.NYSE)
	mkt := &fakeMarket{}
	c, err := newCtx(t, mkt, &fakeUniverse{}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Bars([]string{"AAPL"}, 5)
	want := time.Date(2023, 12, 29, 0, 0, 0, 0, clock.NYSE)
	if !mkt.asOf.Equal(want) {
		t.Fatalf("Bars asOf=%v want %v", mkt.asOf, want)
	}
}

// At or after the close, the anchor is the current session.
func TestContext_BarsAfterTheCloseUsesTheCurrentSession(t *testing.T) {
	now := time.Date(2024, 1, 2, 16, 0, 0, 0, clock.NYSE)
	mkt := &fakeMarket{}
	c, err := newCtx(t, mkt, &fakeUniverse{}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Bars([]string{"AAPL"}, 5)
	want := time.Date(2024, 1, 2, 0, 0, 0, 0, clock.NYSE)
	if !mkt.asOf.Equal(want) {
		t.Fatalf("Bars asOf=%v want %v", mkt.asOf, want)
	}
}

func TestContext_ConstituentsUsesClockDate(t *testing.T) {
	today := time.Date(2024, 1, 2, 14, 30, 0, 0, time.UTC)
	uni := &fakeUniverse{}
	c, err := newCtx(t, &fakeMarket{}, uni, today)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Constituents("SPY")
	want := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	if !uni.asOf.Equal(want) {
		t.Fatalf("Constituents asOf=%v want %v", uni.asOf, want)
	}
}

func TestContext_MissingDepsRejected(t *testing.T) {
	_, err := tfcontext.New(tfcontext.Options{})
	if err == nil {
		t.Fatal("expected error for missing deps")
	}
}

// countingMarket counts how many times the market client is called.
type countingMarket struct {
	calls int
	bars  []order.Bar
}

func (m *countingMarket) Bars(_ context.Context, _ string, _ int, _ time.Time) ([]order.Bar, error) {
	m.calls++
	return m.bars, nil
}

func (m *countingMarket) BarsBatch(ctx context.Context, symbols []string, lookback int, asOf time.Time) (map[string][]order.Bar, error) {
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		bars, err := m.Bars(ctx, symbol, lookback, asOf)
		if err != nil {
			continue
		}
		out[symbol] = bars
	}
	return out, nil
}

// The Context caches bars per symbol per day. Repeated calls on the same
// day must be served from the cache rather than re-fetching.
//
// The cache used to be keyed on the newest bar's date, which is the
// bar's trading day - usually earlier than the day the fetch was made -
// so it never matched and every call went to the market client.
func TestContext_BarsCachedWithinDay(t *testing.T) {
	today := time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)
	mkt := &countingMarket{bars: []order.Bar{
		{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 100},
	}}
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: today},
		Portfolio: fakePortfolio{},
		Market:    mkt,
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		if _, err := c.Bars([]string{"AAPL"}, 1); err != nil {
			t.Fatal(err)
		}
	}
	if mkt.calls != 1 {
		t.Fatalf("market client called %d times, want 1", mkt.calls)
	}
}

// A cache entry fetched for one day must not be reused for another.
func TestContext_BarsNotCachedAcrossDays(t *testing.T) {
	mkt := &countingMarket{bars: []order.Bar{
		{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 100},
	}}
	clk := &backtestClock{t: time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)}
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     clk,
		Portfolio: fakePortfolio{},
		Market:    mkt,
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Bars([]string{"AAPL"}, 1); err != nil {
		t.Fatal(err)
	}
	clk.t = time.Date(2024, 1, 11, 0, 0, 0, 0, time.UTC)
	if _, err := c.Bars([]string{"AAPL"}, 1); err != nil {
		t.Fatal(err)
	}
	if mkt.calls != 2 {
		t.Fatalf("market client called %d times, want 2", mkt.calls)
	}
}

// TestContext_DefaultTradingDayFuncDoesNotPanic verifies that omitting
// IsTradingDay falls back to the weekday calendar instead of panicking
// on a nil function call.
func TestContext_DefaultTradingDayFuncDoesNotPanic(t *testing.T) {
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)},
		Portfolio: fakePortfolio{},
		Market:    &fakeMarket{},
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2024-01-02 is a Tuesday, 2024-01-06 a Saturday.
	if !c.IsTradingDay(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Error("expected Tuesday to be a trading day")
	}
	if c.IsTradingDay(time.Date(2024, 1, 6, 0, 0, 0, 0, time.UTC)) {
		t.Error("expected Saturday to not be a trading day")
	}
}

// TestContext_ModeDefaultsToBacktest verifies the mode default.
func TestContext_ModeDefaultsToBacktest(t *testing.T) {
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)},
		Portfolio: fakePortfolio{},
		Market:    &fakeMarket{},
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Mode(); got != job.ModeBacktest {
		t.Fatalf("Mode()=%q want %q", got, job.ModeBacktest)
	}
}

// TestContext_ExplicitModeIsUsed verifies an explicit mode wins.
func TestContext_ExplicitModeIsUsed(t *testing.T) {
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)},
		Portfolio: fakePortfolio{},
		Market:    &fakeMarket{},
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
		Mode:      job.ModeLive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Mode(); got != job.ModeLive {
		t.Fatalf("Mode()=%q want %q", got, job.ModeLive)
	}
}

// batchMarket serves bars per symbol and counts the calls per symbol.
//
// The counts are kept under a lock, because the Context fetches the
// symbols of a batch concurrently.
type batchMarket struct {
	mu      sync.Mutex
	calls   map[string]int
	batches int
	bars    map[string][]order.Bar
	errs    map[string]error
}

func (m *batchMarket) Bars(_ context.Context, symbol string, _ int, _ time.Time) ([]order.Bar, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls == nil {
		m.calls = map[string]int{}
	}
	m.calls[symbol]++
	if err, ok := m.errs[symbol]; ok {
		return nil, err
	}
	return m.bars[symbol], nil
}

func (m *batchMarket) BarsBatch(ctx context.Context, symbols []string, lookback int, asOf time.Time) (map[string][]order.Bar, error) {
	m.mu.Lock()
	m.batches++
	m.mu.Unlock()
	out := make(map[string][]order.Bar, len(symbols))
	for _, symbol := range symbols {
		bars, err := m.Bars(ctx, symbol, lookback, asOf)
		if err != nil {
			continue
		}
		out[symbol] = bars
	}
	return out, nil
}

func (m *batchMarket) batchCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.batches
}

func (m *batchMarket) callCount(symbol string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[symbol]
}

// newBatchCtx builds a Context over a market that serves the symbols.
func newBatchCtx(t *testing.T, mkt *batchMarket) job.Context {
	t.Helper()
	return newBatchCtxWithLogger(t, mkt, nopLogger{})
}

// newBatchCtxWithLogger builds a Context over a market that serves the
// symbols, with a logger of the caller's choosing.
func newBatchCtxWithLogger(t *testing.T, mkt *batchMarket, log job.Logger) job.Context {
	t.Helper()
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)},
		Portfolio: fakePortfolio{},
		Market:    mkt,
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    log,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A batch of symbols comes back as a map of the symbols the market
// served.
func TestContext_BarsReturnsEverySymbolItServed(t *testing.T) {
	mkt := &batchMarket{bars: map[string][]order.Bar{
		"AAPL": {{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 100}},
		"MSFT": {{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 200}},
	}}
	c := newBatchCtx(t, mkt)

	got, err := c.Bars([]string{"AAPL", "MSFT"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("Bars returned %d symbols, want 2", len(got))
	}
	if len(got["AAPL"]) != 1 || got["AAPL"][0].Close != 100 {
		t.Fatalf("AAPL bars=%v", got["AAPL"])
	}
	if len(got["MSFT"]) != 1 || got["MSFT"][0].Close != 200 {
		t.Fatalf("MSFT bars=%v", got["MSFT"])
	}
}

// A symbol the market cannot serve is left out of the map rather than
// failing the whole batch: one name without history does not stop the
// others.
func TestContext_BarsLeavesOutASymbolTheMarketCannotServe(t *testing.T) {
	mkt := &batchMarket{
		bars: map[string][]order.Bar{
			"AAPL": {{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 100}},
		},
		errs: map[string]error{"MSFT": job.ErrNotFound},
	}
	c := newBatchCtx(t, mkt)

	got, err := c.Bars([]string{"AAPL", "MSFT"}, 1)
	if err != nil {
		t.Fatalf("Bars returned an error for one bad symbol: %v", err)
	}
	if _, ok := got["MSFT"]; ok {
		t.Fatal("MSFT should not be in the map")
	}
	if _, ok := got["AAPL"]; !ok {
		t.Fatal("AAPL should be in the map")
	}
}

// captureLogger keeps the lines the Context logged.
type captureLogger struct {
	mu    sync.Mutex
	lines []string
}

func (c *captureLogger) Info(msg string, fields ...any)  { c.add(msg, fields) }
func (c *captureLogger) Warn(msg string, fields ...any)  { c.add(msg, fields) }
func (c *captureLogger) Error(msg string, fields ...any) { c.add(msg, fields) }

func (c *captureLogger) add(msg string, fields []any) {
	line := msg
	for i := 0; i+1 < len(fields); i += 2 {
		line += fmt.Sprintf(" %v=%v", fields[i], fields[i+1])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

func (c *captureLogger) said(word string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, line := range c.lines {
		if strings.Contains(line, word) {
			return true
		}
	}
	return false
}

// A symbol with no bar for the session has no price for it: it is left
// out rather than handed over with a stale close, and the gap is said
// out loud.
//
// A stale close sizes an order the broker cannot fill: the fill
// happens at the session's close, and the session has no bar.
func TestContext_BarsLeavesOutASymbolWithNoBarForTheSession(t *testing.T) {
	mkt := &batchMarket{bars: map[string][]order.Bar{
		"AAPL": {{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 100}},
		"MSFT": {{Timestamp: time.Date(2024, 1, 8, 0, 0, 0, 0, time.UTC), Close: 200}},
	}}
	log := &captureLogger{}
	c := newBatchCtxWithLogger(t, mkt, log)

	got, err := c.Bars([]string{"AAPL", "MSFT"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["MSFT"]; ok {
		t.Error("a symbol with no bar for the session should not be in the map")
	}
	if _, ok := got["AAPL"]; !ok {
		t.Error("AAPL should be in the map")
	}
	if !log.said("MSFT") {
		t.Errorf("the symbol with no bar for the session was not reported: %v", log.lines)
	}
}

// A short history that ends before the session must not be cached under
// the session: a later, smaller lookback would otherwise be served the
// stale bars as if they were the session's own.
func TestContext_BarsShortHistoryEndingBeforeTheSessionIsNotCached(t *testing.T) {
	// 17:00 ET on Thursday 2024-01-11 - after the close, so the anchor
	// is 2024-01-11. The symbol only has bars through 2024-01-10.
	now := time.Date(2024, 1, 11, 17, 0, 0, 0, clock.NYSE)
	mkt := &batchMarket{bars: map[string][]order.Bar{
		"AAPL": {
			{Timestamp: time.Date(2024, 1, 8, 0, 0, 0, 0, clock.NYSE), Close: 1},
			{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, clock.NYSE), Close: 2},
			{Timestamp: time.Date(2024, 1, 10, 0, 0, 0, 0, clock.NYSE), Close: 3},
		},
	}}
	c, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: now},
		Portfolio: fakePortfolio{},
		Market:    mkt,
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := c.Bars([]string{"AAPL"}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["AAPL"]; ok {
		t.Fatal("a short history should be left out of the map")
	}

	// The smaller lookback must not be served the stale bars cached by
	// the first call.
	got, err = c.Bars([]string{"AAPL"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["AAPL"]; ok {
		t.Fatalf("stale bars were served for the session: %+v", got["AAPL"])
	}
}

// The symbols are asked for in one batch request, so a strategy that
// reads a whole universe pays for one round trip rather than one per
// name.
func TestContext_BarsAsksForTheSymbolsInOneBatch(t *testing.T) {
	mkt := &batchMarket{bars: map[string][]order.Bar{
		"AAPL": {{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 100}},
		"MSFT": {{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 200}},
	}}
	c := newBatchCtx(t, mkt)

	if _, err := c.Bars([]string{"AAPL", "MSFT"}, 1); err != nil {
		t.Fatal(err)
	}
	if n := mkt.batchCalls(); n != 1 {
		t.Fatalf("the market client was asked %d times, want 1", n)
	}
}

// A symbol asked for twice is fetched once.
func TestContext_BarsFetchesASymbolOnce(t *testing.T) {
	mkt := &batchMarket{bars: map[string][]order.Bar{
		"AAPL": {{Timestamp: time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), Close: 100}},
	}}
	c := newBatchCtx(t, mkt)

	if _, err := c.Bars([]string{"AAPL", "AAPL"}, 1); err != nil {
		t.Fatal(err)
	}
	if n := mkt.callCount("AAPL"); n != 1 {
		t.Fatalf("market client called %d times for AAPL, want 1", n)
	}
}

// A request the framework cannot make is an error.
func TestContext_BarsRejectsAnEmptyBatch(t *testing.T) {
	c := newBatchCtx(t, &batchMarket{})
	if _, err := c.Bars(nil, 1); err == nil {
		t.Fatal("expected an error for an empty batch")
	}
	if _, err := c.Bars([]string{"AAPL"}, 0); err == nil {
		t.Fatal("expected an error for a lookback of 0")
	}
	if _, err := c.Bars([]string{"AAPL", ""}, 1); err == nil {
		t.Fatal("expected an error for a blank symbol")
	}
}

// unknownCashPortfolio is an account whose cash could not be
// established: the cash reads as zero, but it is not a balance of zero.
type unknownCashPortfolio struct{ fakePortfolio }

func (unknownCashPortfolio) Cash() float64   { return 0 }
func (unknownCashPortfolio) CashKnown() bool { return false }

// The Context passes on whether the cash is known, so a strategy can
// tell an account holding nothing from an account whose cash could not
// be derived.
func TestContext_CashKnown(t *testing.T) {
	known, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)},
		Portfolio: fakePortfolio{},
		Market:    &fakeMarket{},
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !known.CashKnown() {
		t.Error("a backtest's cash is known")
	}

	unknown, err := tfcontext.New(tfcontext.Options{
		Calendar:  published.New(),
		Clock:     &backtestClock{t: time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)},
		Portfolio: unknownCashPortfolio{},
		Market:    &fakeMarket{},
		Universe:  &fakeUniverse{},
		Config:    fakeConfig{},
		Logger:    nopLogger{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if unknown.CashKnown() {
		t.Error("an account whose cash could not be derived reports a known cash")
	}
	if unknown.Cash() != 0 {
		t.Errorf("cash=%f want 0", unknown.Cash())
	}
}
