package tearsheet_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/tearsheet"
)

// A run stored with no events still carries its bounds back on load.
func TestWriter_LoadRestoresRunBoundsWithoutEvents(t *testing.T) {
	dir := t.TempDir()
	store := newStore(t)
	ctx := context.Background()
	key := "momentum/live"
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	if err := store.Save(ctx, key, tearsheet.Run{
		Strategy: "momentum", Mode: "live", Start: start,
	}, tearsheet.Events{}); err != nil {
		t.Fatal(err)
	}

	w := tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
		WithStore(store, key, tearsheet.Run{Strategy: "momentum", Mode: "live"})
	if err := w.Load(ctx); err != nil {
		t.Fatal(err)
	}
	w.OnEquity(time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), 10_000)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}

	run, _, err := store.Load(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !run.Start.Equal(start) {
		t.Fatalf("run.Start=%v want %v", run.Start, start)
	}
}

// A writer that restarts finds its history back.
//
// This is what a live service does when it is restarted: the second
// writer loads the first one's events, so the tear sheet carries the
// whole run and not only the part since the restart.
func TestWriter_RestartLoadsTheHistoryBack(t *testing.T) {
	dir := t.TempDir()
	store := newStore(t)
	ctx := context.Background()

	day1 := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC)

	// The first run of the service: one trading day, then it stops.
	first := tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
		WithStore(store, "momentum/live", tearsheet.Run{Strategy: "momentum", Mode: "live"})
	first.OnEquity(day1, 10_000)
	first.OnFill(order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100, Time: day1, Commission: 1})
	if err := first.Flush(); err != nil {
		t.Fatal(err)
	}

	// The service starts again. It knows nothing until it loads.
	second := tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
		WithStore(store, "momentum/live", tearsheet.Run{Strategy: "momentum", Mode: "live"})
	if err := second.Load(ctx); err != nil {
		t.Fatal(err)
	}
	second.OnEquity(day2, 10_250)

	rep := second.Report(tearsheet.Meta{Mode: "live"})
	if len(rep.Equity) != 2 {
		t.Fatalf("equity points=%d want 2", len(rep.Equity))
	}
	if rep.Equity[0].Value != 10_000 || rep.Equity[1].Value != 10_250 {
		t.Fatalf("equity=%+v", rep.Equity)
	}
	// The fill the first run recorded is still known, so the trade it
	// opened is still open.
	if len(rep.Trades) != 0 {
		t.Fatalf("trades=%d want 0", len(rep.Trades))
	}
	// The report carries the metadata it was given.
	if rep.Meta.Mode != "live" {
		t.Fatalf("mode=%q want %q", rep.Meta.Mode, "live")
	}
}

// A restored run is matched the same way the run that recorded it was:
// the fill that closed the position is still matched against it.
func TestWriter_RestartMatchesTheTradesTheSameWay(t *testing.T) {
	dir := t.TempDir()
	store := newStore(t)
	ctx := context.Background()

	day1 := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC)

	first := tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
		WithStore(store, "momentum/live", tearsheet.Run{Strategy: "momentum", Mode: "live"})
	first.OnEquity(day1, 10_000)
	first.OnFill(order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100, Time: day1, Commission: 1})
	if err := first.Flush(); err != nil {
		t.Fatal(err)
	}

	second := tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
		WithStore(store, "momentum/live", tearsheet.Run{Strategy: "momentum", Mode: "live"})
	if err := second.Load(ctx); err != nil {
		t.Fatal(err)
	}
	second.OnEquity(day2, 10_250)
	second.OnFill(order.Fill{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Price: 110, Time: day2, Commission: 1})

	rep := second.Report(tearsheet.Meta{Mode: "live"})
	if len(rep.Trades) != 1 {
		t.Fatalf("trades=%d want 1", len(rep.Trades))
	}
	trade := rep.Trades[0]
	if trade.Symbol != "AAPL" || trade.Side != "LONG" || trade.Quantity != 10 {
		t.Fatalf("trade=%+v", trade)
	}
	if trade.PnL != 100-2 {
		t.Fatalf("trade pnl=%v want %v", trade.PnL, 100-2)
	}
}

// One strategy's history is never read as another's.
func TestWriter_HistoryIsPerStrategy(t *testing.T) {
	dir := t.TempDir()
	store := newStore(t)
	ctx := context.Background()
	day := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)

	momentum := tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
		WithStore(store, "momentum/live", tearsheet.Run{Strategy: "momentum", Mode: "live"})
	momentum.OnEquity(day, 10_000)
	if err := momentum.Flush(); err != nil {
		t.Fatal(err)
	}

	value := tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
		WithStore(store, "value/live", tearsheet.Run{Strategy: "value", Mode: "live"})
	if err := value.Load(ctx); err != nil {
		t.Fatal(err)
	}

	rep := value.Report(tearsheet.Meta{Mode: "live"})
	if len(rep.Equity) != 0 {
		t.Fatalf("equity points=%d want 0", len(rep.Equity))
	}
}

// The report carries the metadata it is given.
//
// A metadata that is not set at all falls back to the one the writer
// was given with Meta.
func TestWriter_ReportCarriesTheMeta(t *testing.T) {
	w := tearsheet.NewWriter(t.TempDir(), func(time.Time) string { return "live.html" }, nil)
	w.Meta(tearsheet.Meta{Mode: "live", Currency: "USD"})
	w.OnEquity(time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), 10_000)

	// The metadata passed in is the one the report carries.
	rep := w.Report(tearsheet.Meta{Mode: "backtest", Currency: "EUR"})
	if rep.Meta.Mode != "backtest" || rep.Meta.Currency != "EUR" {
		t.Fatalf("meta=%+v want the meta that was passed in", rep.Meta)
	}

	// A metadata that is not set falls back to the writer's own.
	rep = w.Report(tearsheet.Meta{})
	if rep.Meta.Mode != "live" || rep.Meta.Currency != "USD" {
		t.Fatalf("meta=%+v want the writer's own meta", rep.Meta)
	}
}

// A writer without a store keeps its events to itself.
func TestWriter_WithoutAStore(t *testing.T) {
	w := tearsheet.NewWriter(t.TempDir(), func(time.Time) string { return "live.html" }, nil)
	w.OnEquity(time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), 10_000)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	rep := w.Report(tearsheet.Meta{Mode: "live"})
	if len(rep.Equity) != 1 {
		t.Fatalf("equity points=%d want 1", len(rep.Equity))
	}
}

// The tear sheet of a run is written where the writer was told.
func TestWriter_WritesTheFile(t *testing.T) {
	dir := t.TempDir()
	w := tearsheet.NewWriter(dir, func(day time.Time) string {
		return "live-" + day.Format("2006-01-02") + ".html"
	}, nil)
	w.OnEquity(time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), 10_000)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "live-2026-01-02.html")
	if _, err := os.ReadFile(path); err != nil {
		t.Fatalf("tear sheet not written: %v", err)
	}
}

// A restart keeps the fills, not only the equity samples.
//
// The store replaces what it holds with what the writer gives it, so a
// writer that loaded its history back has to hand the whole run over
// again - otherwise the first restart saves a run with no fills in it
// and the second one finds no trades at all.
func TestWriter_RestartKeepsTheFills(t *testing.T) {
	dir := t.TempDir()
	store := newStore(t)
	ctx := context.Background()
	key := "momentum/live"

	day1 := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC)
	day3 := time.Date(2026, 1, 6, 21, 0, 0, 0, time.UTC)

	newWriter := func() *tearsheet.Writer {
		return tearsheet.NewWriter(dir, func(time.Time) string { return "live.html" }, nil).
			WithStore(store, key, tearsheet.Run{Strategy: "momentum", Mode: "live"})
	}

	// The first run of the service: a round trip, then it stops.
	first := newWriter()
	first.OnEquity(day1, 10_000)
	first.OnFill(order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100, Time: day1})
	first.OnEquity(day2, 10_100)
	first.OnFill(order.Fill{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Price: 110, Time: day2})
	if err := first.Flush(); err != nil {
		t.Fatal(err)
	}

	// The service restarts and carries on for another day.
	second := newWriter()
	if err := second.Load(ctx); err != nil {
		t.Fatal(err)
	}
	second.OnEquity(day3, 10_200)
	if err := second.Flush(); err != nil {
		t.Fatal(err)
	}

	_, evts, err := store.Load(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(evts.Equity) != 3 {
		t.Fatalf("equity points=%d want 3", len(evts.Equity))
	}
	if len(evts.Fills) != 2 {
		t.Fatalf("fills=%d want 2: the restart lost the fills", len(evts.Fills))
	}

	// A second restart still reports the trade the first run made.
	third := newWriter()
	if err := third.Load(ctx); err != nil {
		t.Fatal(err)
	}
	rep := third.Report(tearsheet.Meta{Mode: "live"})
	if len(rep.Trades) != 1 {
		t.Fatalf("closed trades=%d want 1", len(rep.Trades))
	}
	if len(rep.OpenPositions) != 0 {
		t.Fatalf("open positions=%d want 0", len(rep.OpenPositions))
	}
}

// A writer told to write at the end holds the tear sheet back until
// Flush: a backtest's file name does not change from day to day, so a
// write at every rollover only renders the same file again.
func TestWriter_WriteAtEndHoldsTheFileUntilFlush(t *testing.T) {
	dir := t.TempDir()
	w := tearsheet.NewWriter(dir, func(time.Time) string { return "backtest.html" }, nil).WriteAtEnd()

	day1 := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC)
	w.OnEquity(day1, 10_000)
	w.OnEquity(day2, 10_100)

	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("the tear sheet was written %d times before the run ended", len(entries))
	}

	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(filepath.Join(dir, "backtest.html")); err != nil {
		t.Fatalf("tear sheet not written: %v", err)
	}
}

// recordingStore is a store that can append. It keeps the whole run and
// records where each append started.
type recordingStore struct {
	mu     sync.Mutex
	events tearsheet.Events
	from   [][2]int
}

func (s *recordingStore) Save(_ context.Context, _ string, _ tearsheet.Run, evts tearsheet.Events) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = evts
	return nil
}

func (s *recordingStore) Append(_ context.Context, _ string, _ tearsheet.Run, evts tearsheet.Events, fromEquity, fromFills int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.from = append(s.from, [2]int{fromEquity, fromFills})
	s.events = evts
	return nil
}

func (s *recordingStore) Load(context.Context, string) (tearsheet.Run, tearsheet.Events, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return tearsheet.Run{}, s.events, nil
}

func (s *recordingStore) Runs(context.Context, string) ([]tearsheet.Run, error) { return nil, nil }

func (s *recordingStore) appended() [][2]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][2]int, len(s.from))
	copy(out, s.from)
	return out
}

// A store that can append is given only the events it does not hold
// yet - the ones since the last save, or since the run was loaded back.
func TestWriter_AppendsOnlyTheNewEvents(t *testing.T) {
	store := &recordingStore{}
	newWriter := func() *tearsheet.Writer {
		return tearsheet.NewWriter(t.TempDir(), func(time.Time) string { return "live.html" }, nil).
			WithStore(store, "momentum/live", tearsheet.Run{Strategy: "momentum", Mode: "live"})
	}

	day1 := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC)
	day3 := time.Date(2026, 1, 6, 21, 0, 0, 0, time.UTC)

	first := newWriter()
	first.OnEquity(day1, 10_000)
	first.OnFill(order.Fill{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100, Time: day1})
	first.OnEquity(day2, 10_100)

	want := [][2]int{{0, 0}, {1, 0}, {1, 1}}
	if got := store.appended(); len(got) != len(want) {
		t.Fatalf("appends=%v want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("appends=%v want %v", got, want)
			}
		}
	}

	// A restart appends from what it loaded, not from nothing.
	second := newWriter()
	if err := second.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	second.OnEquity(day3, 10_200)
	if got := store.appended(); len(got) != 4 || got[3] != [2]int{2, 1} {
		t.Fatalf("appends=%v want a fourth from {2 1}", got)
	}
}
