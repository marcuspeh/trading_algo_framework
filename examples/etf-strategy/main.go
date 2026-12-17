// etf-strategy trades QQQ itself for the whole backtest, instead of
// the constituents of an index ETF.
//
// The point of the example is the universe: the strategy names its
// instrument up front and never refreshes it, so the same symbol is
// traded on every session of the backtest. The framework still wants
// a universe.Client, and clients.NewFixedUniverse is the one that
// serves a fixed list.
//
// The signal is the same moving-average crossover the simple-strategy
// example uses, with the slow average as the stop loss:
//
//   - long when the SMA50 is above the SMA200, short when it is below
//   - the SMA200 is the stop loss as well: a long is closed when the
//     close falls to it, a short when the close rises to it
//   - a position is also closed when the crossover turns the other way
//   - the position is sized at the whole portfolio, less a small cash
//     buffer for the costs of the fill, since it is the only one the
//     universe holds
//
// Everything the strategy reads comes from the market-data-service:
// the daily bars. The exchange calendar is the published NYSE
// schedule. The service has to be running:
//
//	docker compose -f ../market-data-service/docker-compose.yml up -d
//
// Run from the repo root:
//
//	go run ./examples/etf-strategy
package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	indicators "github.com/marcuspeh/indicators-go"
	marketdata "github.com/marcuspeh/market-data-service/sdk/go"
	"github.com/marcuspeh/trading-framework/app"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/config"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/logging"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/tearsheet"
)

const (
	// fastPeriod and slowPeriod are the SMA windows of the crossover.
	// The slow one is also the stop loss.
	fastPeriod = 50
	slowPeriod = 200

	// universeKey is what the strategy asks the universe client for.
	// The fixed universe serves the same symbol for every session and
	// every date, so the key is only a name the strategy passes on.
	universeKey = "QQQ"

	// cashBuffer is the share of the portfolio kept in cash, so the
	// slippage and the commission the fill adds on top of the price
	// the position was sized at do not push the cash negative.
	cashBuffer = 0.01
)

// tradedSymbols are the instruments the strategy trades. They are the
// same for every session: there is no universe to refresh.
var tradedSymbols = []string{"QQQ"}

// setup is what the strategy knows about one symbol on one day.
type setup struct {
	symbol string
	// price is the last close.
	price float64
	// smaFast and smaSlow are the two moving averages.
	smaFast float64
	smaSlow float64
}

// long reports whether the crossover asks for a long position.
func (s setup) long() bool { return s.smaFast > s.smaSlow }

// short reports whether the crossover asks for a short position.
func (s setup) short() bool { return s.smaFast < s.smaSlow }

// computeSetup reads the crossover off a symbol's bars.
//
// The indicator maths runs on the framework's bars. order.Bar is the
// library's bar type, so it feeds straight in.
func computeSetup(symbol string, bars []order.Bar) setup {
	fast := indicators.NewSMA(fastPeriod)
	slow := indicators.NewSMA(slowPeriod)

	var f, sl float64
	for i := range bars {
		f = fast.Update(&bars[i])
		sl = slow.Update(&bars[i])
	}

	price := bars[len(bars)-1].Close
	return setup{
		symbol:  symbol,
		price:   price,
		smaFast: f,
		smaSlow: sl,
	}
}

func rebalance(ctx job.Context, date time.Time) ([]order.Order, error) {
	if !ctx.IsTradingDay(date) {
		return nil, nil
	}

	// The symbols to trade. The fixed universe answers with the same
	// one on every session, so the strategy trades it for the whole
	// backtest.
	syms, err := ctx.Constituents(universeKey)
	if err != nil {
		return nil, err
	}
	if len(syms) == 0 {
		return nil, nil
	}

	// The framework fetches the bars for every symbol at once, so the
	// ones it could not serve are simply the ones missing from the map.
	bars, err := ctx.Bars(syms, slowPeriod)
	if err != nil {
		return nil, err
	}
	setups := make([]setup, 0, len(syms))
	for _, sym := range syms {
		b, ok := bars[sym]
		if !ok || len(b) < slowPeriod {
			// A symbol with no history yet has no crossover: the
			// slow average needs slowPeriod closes before it means
			// anything. It is skipped, not fatal.
			ctx.Logger().Warn("symbol skipped",
				"symbol", sym,
				"reason", "not enough history",
				"bars", len(b),
			)
			continue
		}
		setups = append(setups, computeSetup(sym, b))
	}
	if len(setups) == 0 {
		return nil, nil
	}

	// What the strategy holds today.
	held := map[string]float64{}
	for _, p := range ctx.Positions() {
		held[p.Symbol] = p.Quantity
	}

	var closes []order.Order
	var exited int

	for _, s := range setups {
		qty, ok := held[s.symbol]
		if !ok {
			continue
		}
		switch {
		case qty > 0 && (s.price <= s.smaSlow || s.short()):
			// The long is done: the SMA200 stop was hit, or the
			// crossover turned and says the other side.
			closes = append(closes, order.Order{
				Symbol: s.symbol, Side: order.Sell, Quantity: qty, Type: order.Market,
			})
			exited++
		case qty < 0 && (s.price >= s.smaSlow || s.long()):
			// The short is done, for the same two reasons.
			closes = append(closes, order.Order{
				Symbol: s.symbol, Side: order.Buy, Quantity: -qty, Type: order.Market,
			})
			exited++
		}
	}

	// The names that want a position and do not have one. A name that
	// was closed today is not one of them: it acts once a day.
	var candidates []setup
	for _, s := range setups {
		if _, ok := held[s.symbol]; ok {
			continue
		}
		if s.long() || s.short() {
			candidates = append(candidates, s)
		}
	}

	// The cash has to be known before an entry is sized. A live
	// account whose cash could not be derived reads as zero, and an
	// entry sized off that zero would be funded by a figure the
	// framework could not vouch for. Exits do not depend on the cash,
	// so they still go out.
	opens := candidates
	if !ctx.CashKnown() {
		ctx.Logger().Warn("cash is unknown; no new positions today",
			"date", date.Format("2006-01-02"),
		)
		opens = nil
	}

	// The symbol gets an equal share of the portfolio - with one symbol
	// in the universe that is the whole portfolio - less the cash
	// buffer. A symbol the service could not serve keeps its share in
	// cash.
	value := ctx.PortfolioValue()
	budget := value * (1 - cashBuffer) / float64(len(syms))
	cash := ctx.Cash()

	// The last close of every name, which is the price the day's
	// orders fill at.
	priceOf := make(map[string]float64, len(setups))
	for _, s := range setups {
		priceOf[s.symbol] = s.price
	}

	orders := make([]order.Order, 0, len(closes)+len(opens))
	orders = append(orders, closes...)

	// The closes come first: a long's sale frees cash before the next
	// entry is sized. A short's cover spends that cash, it does not
	// free it.
	for _, o := range closes {
		cash += cashChange(o, priceOf)
	}

	for _, s := range opens {
		side := order.Buy
		if s.short() {
			side = order.Sell
		}
		qty := math.Floor(budget / s.price)
		if qty < 1 {
			ctx.Logger().Warn("position too small to open",
				"symbol", s.symbol,
				"price", s.price,
				"budget", budget,
			)
			continue
		}
		if side == order.Buy && qty*s.price > cash {
			// The portfolio cannot fund the position at its equal
			// share, so it is sized at what the cash can buy - less
			// the buffer, so the fill's costs still fit.
			qty = math.Floor(cash * (1 - cashBuffer) / s.price)
			if qty < 1 {
				ctx.Logger().Warn("not enough cash to open",
					"symbol", s.symbol,
					"price", s.price,
					"cash", cash,
				)
				continue
			}
		}
		o := order.Order{Symbol: s.symbol, Side: side, Quantity: qty, Type: order.Market}
		cash += cashChange(o, priceOf)
		orders = append(orders, o)
	}

	ctx.Logger().Info("rebalance",
		"date", date.Format("2006-01-02"),
		"portfolio_value", value,
		"cash", ctx.Cash(),
		"positions", len(held),
		"candidates", len(candidates),
		"exited", exited,
		"orders", len(orders),
	)

	return orders, nil
}

// cashChange is what an order does to the cash, at the last close.
//
// A buy spends cash and a sell raises it. It is an estimate: the fill
// carries slippage and a commission, so the real cash differs a little.
// It is enough to keep the strategy from spending money it does not
// have.
func cashChange(o order.Order, priceOf map[string]float64) float64 {
	notional := o.Quantity * priceOf[o.Symbol]
	if o.Side == order.Buy {
		return -notional
	}
	return notional
}

// marketDataURL is where the market-data-service runs.
//
// It is the same variable the reference algo reads, so both talk to the
// same service. An empty value leaves the SDK on its own default.
func marketDataURL() string {
	return os.Getenv("MARKET_DATA_URL")
}

// backtestWindow is the window the example runs over: 1 January 2018
// to 30 November 2026.
//
// The strategy needs 200 sessions of history before it can read a
// crossover, so the window is where the service's history is, not
// where the strategy's is. Change the dates to move it.
func backtestWindow() (start, end time.Time) {
	start = time.Date(2018, 1, 1, 0, 0, 0, 0, clock.NYSE)
	end = time.Date(2026, 11, 30, 0, 0, 0, 0, clock.NYSE)
	return start, end
}

func main() {
	// The market-data-service is the source of the daily bars. A
	// backtest can use the published NYSE calendar instead of asking
	// the service about one date at a time.
	md := marketdata.NewClient(marketDataURL())
	cal := published.New()

	// The market adapter serves the strategy and the fill model from
	// the same cached series, so the two can never see different
	// prices. Its logger says when the service could not serve a
	// symbol.
	market := clients.NewMarket(md, cal).WithLogger(logging.NewTextLogger(os.Stdout))

	// The universe is the ETF itself. The framework asks the universe
	// client for the symbols to trade on every session, and this one
	// always answers with the same one.
	universe := clients.NewFixedUniverse(tradedSymbols)

	cfg := config.NewMap(map[string]string{
		"strategy": "etf",
	})

	start, end := backtestWindow()

	// The strategy names itself, so its tear sheets and its history
	// are its own and not another strategy's.
	store, err := tearsheet.NewSQLiteStore(filepath.Join("tearsheets", "etf-strategy.db"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "tearsheet store:", err)
		os.Exit(1)
	}
	defer store.Close()

	a := app.NewApp(
		app.WithCalendarProvider(cal),
		app.WithBacktest(app.BacktestConfig{
			Start:        start,
			End:          end,
			StartingCash: 10_000,

			SlippageBps: 5,
			Commission:  1,
		}),
		app.WithMarketClient(market),
		app.WithUniverseClient(universe),
		app.WithConfigClient(cfg),
		app.WithStdoutLogger(),
		app.WithStrategyID("etf-strategy"),
		app.WithTearsheetStore(store),
	)

	if err := a.RegisterJob(job.Job{
		Name: "rebalance",
		// At the close, so the job runs when the exchange does: 16:00
		// on an ordinary day, 13:00 on an early-close day.
		Time:    job.AtClose(),
		Handler: rebalance,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "register rebalance:", err)
		os.Exit(1)
	}

	if err := a.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "app:", err)
		os.Exit(1)
	}
}
