package execution

import (
	"context"
	"fmt"
	"time"

	"github.com/marcuspeh/go-tools/goroutine"
	"github.com/marcuspeh/trading-framework/broker"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
)

// PriceLookup supplies the price a position is marked at.
//
// The market client satisfies it. The reconciler uses it to derive the
// account's cash, which the broker does not report.
//
// The marks are asked for in one batch: the positions share a window,
// so the service is asked once for all of them rather than once per
// position.
type PriceLookup interface {
	BarsBatch(ctx context.Context, symbols []string, lookback int, asOf time.Time) (map[string][]order.Bar, error)
}

// Reconciler overwrites a portfolio.Live with broker state. The broker
// is the source of truth.
type Reconciler struct {
	broker  Client
	logger  Logger
	mirror  *portfolio.Live
	prices  PriceLookup
	session *clock.Session
}

type Logger interface {
	Info(msg string, fields ...any)
	Warn(msg string, fields ...any)
	Error(msg string, fields ...any)
}

// NewReconciler returns a Reconciler.
//
// The price lookup and session are optional. Without them the cash
// balance cannot be derived, and the mirror reports that its cash is
// unknown rather than reporting zero.
func NewReconciler(b Client, m *portfolio.Live, log Logger) *Reconciler {
	if log == nil {
		log = nopLogger{}
	}
	return &Reconciler{broker: b, mirror: m, logger: log}
}

// WithPrices supplies the price lookup and session the reconciler
// derives cash from.
func (r *Reconciler) WithPrices(p PriceLookup, session *clock.Session) *Reconciler {
	r.prices = p
	r.session = session
	return r
}

// Result is the broker-truth snapshot written into the mirror.
type Result struct {
	Positions  int
	OpenOrders int
	HasNAV     bool
	NAV        float64
	HasCash    bool
	Cash       float64
}

// Reconcile fetches broker positions, open orders, and NAV concurrently
// and writes them into the mirror. NAV failure is non-fatal.
//
// The cash balance is derived from the NAV and the position marks:
// cash = NAV - the market value of the positions. A position with no
// mark leaves the cash unknown, because a cash figure computed from a
// missing price would be wrong rather than merely imprecise.
func (r *Reconciler) Reconcile(ctx context.Context) (Result, error) {
	if r.broker == nil {
		return Result{}, fmt.Errorf("live reconciler: no broker client")
	}
	if r.mirror == nil {
		return Result{}, fmt.Errorf("live reconciler: no mirror portfolio")
	}

	var (
		bps    []broker.PositionResponse
		bos    []broker.OpenOrderResponse
		nav    *broker.AccountNAVResponse
		navErr error
	)

	g := goroutine.NewErrGroup()
	g.Run(ctx, func() error {
		var err error
		bps, err = r.broker.GetPositions(ctx)
		return err
	})
	g.Run(ctx, func() error {
		var err error
		bos, err = r.broker.GetOpenOrders(ctx)
		return err
	})
	g.Run(ctx, func() error {
		nav, navErr = r.broker.GetAccountNAV(ctx)
		return nil
	})
	if err := g.Wait(); err != nil {
		return Result{}, fmt.Errorf("live reconciler: %w", err)
	}

	hasNav := false
	navVal := 0.0
	if navErr != nil {
		r.logger.Warn("reconcile: account NAV unavailable", "err", navErr.Error())
	} else if nav != nil {
		hasNav = true
		navVal = nav.NAV
	}

	positions := make([]order.Position, 0, len(bps))
	for _, bp := range bps {
		positions = append(positions, toFrameworkPosition(bp))
	}

	cash, hasCash := r.deriveCash(ctx, navVal, hasNav, positions)

	r.mirror.Sync(portfolio.LiveSnapshot{
		Positions: positions,
		NAV:       navVal,
		HasNAV:    hasNav,
		Cash:      cash,
		HasCash:   hasCash,
	})

	r.logger.Info("reconcile complete",
		"positions", len(positions),
		"open_orders", len(bos),
		"has_nav", hasNav,
		"nav", navVal,
		"has_cash", hasCash,
	)

	return Result{
		Positions:  len(positions),
		OpenOrders: len(bos),
		HasNAV:     hasNav,
		NAV:        navVal,
		HasCash:    hasCash,
		Cash:       cash,
	}, nil
}

// deriveCash computes the account's cash from the NAV and the market
// value of the positions.
//
// The marks come from the same session the strategy sees, so the
// derived cash and the strategy's view of the account agree. A mark has
// to be that session's own bar: when the service has not published it
// yet, the newest bar it has is an earlier session's, and valuing a
// position at it would leave the cash quietly wrong.
//
// The NAV and the marks also have to be about the same moment. The
// broker values the account live, so between the open and the close
// the NAV carries the session's intraday P&L while the marks are the
// previous session's close. The difference between the two would land
// in the cash, so the cash is reported unknown instead.
func (r *Reconciler) deriveCash(ctx context.Context, nav float64, hasNav bool, positions []order.Position) (float64, bool) {
	if !hasNav || r.prices == nil || r.session == nil {
		return 0, false
	}

	now := r.session.Clock().Now()
	today := clock.NYSEStartOfDay(now)
	asOf := r.session.Anchor(now)

	if r.session.IsTradingDay(today) && now.After(r.session.Open(today)) && now.Before(r.session.Close(today)) {
		// The account is valued live and the marks are a session old,
		// so the intraday P&L would be booked as cash.
		r.logger.Warn("reconcile: the account is valued intraday",
			"session", today.Format("2006-01-02"),
		)
		return 0, false
	}

	symbols := make([]string, 0, len(positions))
	seen := make(map[string]bool, len(positions))
	for _, pos := range positions {
		if pos.Quantity == 0 || seen[pos.Symbol] {
			continue
		}
		seen[pos.Symbol] = true
		symbols = append(symbols, pos.Symbol)
	}
	if len(symbols) == 0 {
		return nav, true
	}

	bars, err := r.prices.BarsBatch(ctx, symbols, 1, asOf)
	if err != nil {
		r.logger.Warn("reconcile: no marks for the positions", "err", err.Error())
		return 0, false
	}

	marketValue := 0.0
	for _, pos := range positions {
		if pos.Quantity == 0 {
			continue
		}
		series := bars[pos.Symbol]
		if len(series) == 0 {
			// A position with no mark leaves the cash unknown: a
			// cash figure built on a missing price would be wrong,
			// not merely imprecise.
			r.logger.Warn("reconcile: no mark for a position",
				"symbol", pos.Symbol,
				"as_of", asOf.Format("2006-01-02"),
			)
			return 0, false
		}
		mark := series[len(series)-1]
		if !sameDate(mark.Timestamp, asOf) {
			// The session's bar is not published yet, so the newest bar
			// is an earlier session's. It is a price, but not the one
			// the strategy would read for this session, so the cash
			// derived from it would be wrong rather than imprecise.
			r.logger.Warn("reconcile: no mark for the session",
				"symbol", pos.Symbol,
				"as_of", asOf.Format("2006-01-02"),
				"last_bar", mark.Timestamp.Format("2006-01-02"),
			)
			return 0, false
		}
		marketValue += pos.Quantity * mark.Close
	}
	return nav - marketValue, true
}

// sameDate reports whether two times fall on the same calendar date.
func sameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

type nopLogger struct{}

func (nopLogger) Info(string, ...any)  {}
func (nopLogger) Warn(string, ...any)  {}
func (nopLogger) Error(string, ...any) {}
