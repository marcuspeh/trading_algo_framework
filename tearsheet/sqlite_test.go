package tearsheet_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/tearsheet"
)

// A run that is saved is loaded back as it was.
func TestSQLiteStore_SaveAndLoad(t *testing.T) {
	store := newStore(t)

	run := tearsheet.Run{
		Strategy: "momentum",
		Mode:     "live",
		Start:    time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		End:      time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		Starting: 10_000,
		Currency: "USD",
	}
	evts := tearsheet.Events{
		Equity: []tearsheet.Point{
			{Time: time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), Value: 10_000, Open: 0},
			{Time: time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC), Value: 10_250, Open: 2},
		},
		Fills: []order.Fill{
			{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100, Time: time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), Commission: 1},
			{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Price: 110, Time: time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC), Commission: 1},
		},
	}

	if err := store.Save(context.Background(), "momentum/live", run, evts); err != nil {
		t.Fatal(err)
	}

	gotRun, gotEvts, err := store.Load(context.Background(), "momentum/live")
	if err != nil {
		t.Fatal(err)
	}
	if gotRun.Strategy != "momentum" || gotRun.Mode != "live" {
		t.Fatalf("run=%+v", gotRun)
	}
	if gotRun.Starting != 10_000 || gotRun.Currency != "USD" {
		t.Fatalf("run=%+v", gotRun)
	}
	if !gotRun.Start.Equal(run.Start) || !gotRun.End.Equal(run.End) {
		t.Fatalf("run bounds=%v..%v", gotRun.Start, gotRun.End)
	}
	if len(gotEvts.Equity) != 2 {
		t.Fatalf("equity points=%d want 2", len(gotEvts.Equity))
	}
	if gotEvts.Equity[1].Value != 10_250 || gotEvts.Equity[1].Open != 2 {
		t.Fatalf("equity=%+v", gotEvts.Equity[1])
	}
	if len(gotEvts.Fills) != 2 {
		t.Fatalf("fills=%d want 2", len(gotEvts.Fills))
	}
	if gotEvts.Fills[1].Side != order.Sell || gotEvts.Fills[1].Price != 110 {
		t.Fatalf("fill=%+v", gotEvts.Fills[1])
	}
}

// Saving a run twice leaves one copy of it, not two.
func TestSQLiteStore_SaveReplaces(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	run := tearsheet.Run{Strategy: "momentum", Mode: "live"}

	first := tearsheet.Events{Equity: []tearsheet.Point{
		{Time: time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), Value: 10_000},
	}}
	if err := store.Save(ctx, "momentum/live", run, first); err != nil {
		t.Fatal(err)
	}

	second := tearsheet.Events{Equity: []tearsheet.Point{
		{Time: time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), Value: 10_000},
		{Time: time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC), Value: 10_250},
	}}
	if err := store.Save(ctx, "momentum/live", run, second); err != nil {
		t.Fatal(err)
	}

	_, evts, err := store.Load(ctx, "momentum/live")
	if err != nil {
		t.Fatal(err)
	}
	if len(evts.Equity) != 2 {
		t.Fatalf("equity points=%d want 2", len(evts.Equity))
	}
}

// A live run has no bounds. Saving its zero start and end and loading
// them back must leave them zero, not shift them into year 0.
func TestSQLiteStore_ZeroRunBoundsStayZero(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	key := "momentum/live"
	run := tearsheet.Run{Strategy: "momentum", Mode: "live"}
	evts := tearsheet.Events{Equity: []tearsheet.Point{
		{Time: time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), Value: 10_000},
	}}

	if err := store.Save(ctx, key, run, evts); err != nil {
		t.Fatal(err)
	}

	got, _, err := store.Load(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Start.IsZero() || !got.End.IsZero() {
		t.Fatalf("run bounds=%v..%v want zero times", got.Start, got.End)
	}

	runs, err := store.Runs(ctx, "momentum")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || !runs[0].Start.IsZero() || !runs[0].End.IsZero() {
		t.Fatalf("runs=%+v want zero bounds", runs)
	}
}

// A key that was never saved is empty, not an error.
func TestSQLiteStore_LoadUnknownKey(t *testing.T) {
	store := newStore(t)

	run, evts, err := store.Load(context.Background(), "nothing/here")
	if err != nil {
		t.Fatal(err)
	}
	if run.Strategy != "" || len(evts.Equity) != 0 {
		t.Fatalf("run=%+v evts=%+v", run, evts)
	}
}

// The runs of a strategy are listed, and only its own.
func TestSQLiteStore_Runs(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()

	for _, key := range []string{"momentum/live", "momentum/backtest", "value/live"} {
		if err := store.Save(ctx, key, tearsheet.Run{Strategy: key, Mode: "live"}, tearsheet.Events{}); err != nil {
			t.Fatal(err)
		}
	}

	runs, err := store.Runs(ctx, "momentum/live")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Strategy != "momentum/live" {
		t.Fatalf("runs=%+v", runs)
	}
}

// A run that is loaded back is grouped by the day it was traded on, and
// not by the day its timestamps fall on in UTC.
func TestSQLiteStore_LoadRestoresTheNYSEday(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	key := "momentum/live"

	// 4pm and 9pm on 2 January, in NYSE time, and 9pm on 31 January.
	// The second sample is 2am on 3 January in UTC, and the third is
	// 2am on 1 February in UTC.
	evts := tearsheet.Events{Equity: []tearsheet.Point{
		{Time: time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC), Value: 10_000},
		{Time: time.Date(2026, 1, 3, 2, 0, 0, 0, time.UTC), Value: 10_250},
		{Time: time.Date(2026, 2, 1, 2, 0, 0, 0, time.UTC), Value: 10_500},
	}}
	run := tearsheet.Run{Strategy: "momentum", Mode: "live"}
	if err := store.Save(ctx, key, run, evts); err != nil {
		t.Fatal(err)
	}

	// A service that restarts loads its history back and carries on.
	w := tearsheet.NewWriter(t.TempDir(), func(day time.Time) string { return "tearsheet.html" }, nil).
		WithStore(store, key, run)
	if err := w.Load(ctx); err != nil {
		t.Fatal(err)
	}
	rep := w.Report(tearsheet.Meta{})

	// The two samples of 2 January are one day, and the last of them
	// is the one the day closes on.
	if len(rep.Daily) != 2 {
		t.Fatalf("daily points=%d want 2: %+v", len(rep.Daily), rep.Daily)
	}
	if got := rep.Daily[0].Time.Format("2006-01-02"); got != "2026-01-02" {
		t.Fatalf("first day=%s want 2026-01-02", got)
	}
	if rep.Daily[0].Value != 10_250 {
		t.Fatalf("the close of 2 January=%v want 10250", rep.Daily[0].Value)
	}
	if got := rep.Daily[1].Time.Format("2006-01-02"); got != "2026-01-31" {
		t.Fatalf("second day=%s want 2026-01-31", got)
	}

	// The month is the month the run was traded in, and not the month
	// the last sample falls on in UTC.
	if len(rep.Monthly) != 1 || rep.Monthly[0].Month != "2026-01" {
		t.Fatalf("monthly=%+v want a single 2026-01", rep.Monthly)
	}
}

// newStore returns a store backed by a temporary file.
func newStore(t *testing.T) *tearsheet.SQLiteStore {
	t.Helper()
	store, err := tearsheet.NewSQLiteStore(filepath.Join(t.TempDir(), "tearsheets.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// Appending records the events the store does not hold yet and leaves
// the run whole.
func TestSQLiteStore_Append(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	run := tearsheet.Run{Strategy: "momentum", Mode: "live"}
	key := "momentum/live"
	day := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)

	first := tearsheet.Events{
		Equity: []tearsheet.Point{{Time: day, Value: 10_000}},
		Fills:  []order.Fill{{Symbol: "AAPL", Side: order.Buy, Quantity: 10, Price: 100, Time: day}},
	}
	if err := store.Save(ctx, key, run, first); err != nil {
		t.Fatal(err)
	}

	second := tearsheet.Events{
		Equity: append(first.Equity, tearsheet.Point{Time: day.AddDate(0, 0, 1), Value: 10_250}),
		Fills:  append(first.Fills, order.Fill{Symbol: "AAPL", Side: order.Sell, Quantity: 10, Price: 110, Time: day.AddDate(0, 0, 1)}),
	}
	if err := store.Append(ctx, key, run, second, 1, 1); err != nil {
		t.Fatal(err)
	}

	_, got, err := store.Load(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Equity) != 2 || len(got.Fills) != 2 {
		t.Fatalf("equity=%d fills=%d want 2 and 2", len(got.Equity), len(got.Fills))
	}
	if got.Equity[1].Value != 10_250 || got.Fills[1].Side != order.Sell {
		t.Fatalf("the appended events are not what was stored: %+v %+v", got.Equity[1], got.Fills[1])
	}
}

// Appending a run that is shorter than what is stored leaves the
// shorter run, exactly as saving it would.
func TestSQLiteStore_AppendReplacesFromTheGivenPositions(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	run := tearsheet.Run{Strategy: "momentum", Mode: "live"}
	key := "momentum/live"
	day := time.Date(2026, 1, 2, 21, 0, 0, 0, time.UTC)

	long := tearsheet.Events{Equity: []tearsheet.Point{
		{Time: day, Value: 10_000},
		{Time: day.AddDate(0, 0, 1), Value: 10_100},
		{Time: day.AddDate(0, 0, 2), Value: 10_200},
	}}
	if err := store.Save(ctx, key, run, long); err != nil {
		t.Fatal(err)
	}

	short := tearsheet.Events{Equity: long.Equity[:2]}
	if err := store.Append(ctx, key, run, short, 1, 0); err != nil {
		t.Fatal(err)
	}

	_, got, err := store.Load(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Equity) != 2 {
		t.Fatalf("equity points=%d want 2", len(got.Equity))
	}
}
