package clients

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	marketdata "github.com/marcuspeh/market-data-service/sdk/go"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/logging"
	"github.com/marcuspeh/trading-framework/market"
	"github.com/marcuspeh/trading-framework/order"
)

// DefaultMarketTimeout bounds a call to the market-data service. The
// SDK sets no timeout on its HTTP client, so without one a stalled
// service would hang the caller indefinitely.
const DefaultMarketTimeout = 30 * time.Second

// maxBatchTimeout caps the deadline a batch request is given.
//
// The service answers a batch by fetching its symbols a few at a time,
// so a batch of a whole universe takes far longer than a single
// symbol's worth of deadline.
const maxBatchTimeout = 10 * time.Minute

// prefetchChunkDays is how many calendar days ahead of a request the
// adapter prefetches.
//
// The prefetch is done in chunks rather than in one request for the
// whole horizon: a horizon spanning nine years would ask the service
// for millions of bars in a single response, which is more than the
// service can answer in one piece. A chunk keeps each response to a
// size the service can serve, and still leaves the adapter asking it
// once per chunk rather than once per session.
const prefetchChunkDays = 180

// secondsPerDay is how many seconds a calendar day holds.
const secondsPerDay = 24 * 60 * 60

// MarketSource is the subset of marketdata.Client functionality the
// market adapter needs. It mirrors the SDK's daily-bar and constituents
// methods.
type MarketSource interface {
	GetBars(ctx context.Context, ticker string, from, to time.Time) (*marketdata.BarsResponse, error)
	GetBarsBatch(ctx context.Context, symbols []string, from, to time.Time) (*marketdata.BatchBarsResponse, error)
	GetConstituents(ctx context.Context, symbol string, date time.Time) (*marketdata.ConstituentResponse, error)
}

// IntradayMarketSource is the part of the SDK the adapter needs for
// minute bars. It is separate from MarketSource so a source that only
// serves daily bars still satisfies MarketSource.
type IntradayMarketSource interface {
	GetBarsWithInterval(ctx context.Context, ticker string, from, to time.Time, interval string) (*marketdata.BarsResponse, error)
}

// Market adapts the market-data-service SDK to the framework's
// market.Client interface.
//
// The SDK's GetBars endpoint returns a date range; we translate the
// (symbol, lookback, asOf) request into [from, asOf] inclusive and
// trim to the most recent `lookback` rows.
//
// The adapter keeps the bars it has fetched. A backtest walks the
// calendar one day at a time, and without a cache every day would
// re-read the whole window from the service; with one, each day costs
// a single bar.
type Market struct {
	client   MarketSource
	calendar calendar.Provider
	timeout  time.Duration
	horizon  time.Time
	log      job.Logger

	mu          sync.Mutex
	cache       map[string][]order.Bar
	coverage    map[string]*coverage
	minuteCache map[minuteKey][]order.Bar
}

// minuteKey identifies a session's one-minute bars in the cache.
type minuteKey struct {
	symbol string
	date   string
}

// Compile-time proof that the adapter can also supply prices to a
// fill model.
var _ market.BarProvider = (*Market)(nil)
var _ market.MinuteBarProvider = (*Market)(nil)

// NewMarket returns a market adapter over the market-data service.
//
// The calendar is the exchange calendar: the adapter asks it which days
// the exchange traded to work out the window of bars to request. It is
// the same provider the App trades on, so the two cannot disagree
// about the session a bar belongs to.
func NewMarket(c MarketSource, cal calendar.Provider) *Market {
	return &Market{
		client:      c,
		calendar:    cal,
		timeout:     DefaultMarketTimeout,
		log:         logging.Nop(),
		cache:       map[string][]order.Bar{},
		coverage:    map[string]*coverage{},
		minuteCache: map[minuteKey][]order.Bar{},
	}
}

// WithLogger sets the logger the adapter reports to.
//
// It is what the adapter says through when the service could not serve
// a symbol of a batch. The default discards the line.
func (m *Market) WithLogger(l job.Logger) *Market {
	if l != nil {
		m.log = l
	}
	return m
}

// WithHorizon sets the last date the adapter needs bars for.
//
// A backtest knows the day it runs to. With a horizon, the adapter
// fetches a symbol's whole history in one request when it first needs
// it, rather than a day's worth at a time. One request per symbol
// instead of one per day.
func (m *Market) WithHorizon(end time.Time) *Market {
	m.SetHorizon(end)
	return m
}

// SetHorizon sets the last date the adapter needs bars for.
//
// A backtest knows the day it runs to, so the adapter is told how far
// ahead to prefetch: it fills its cache a chunk at a time, and asks
// the service once per chunk instead of once per session.
//
// The horizon does not shorten the series the adapter serves. Every
// read is trimmed to the session it was asked for, so a bar the
// strategy has not reached yet is never in its hands.
//
// The horizon is a trading date, so it is anchored on the NYSE
// calendar like every other date the adapter works with.
func (m *Market) SetHorizon(end time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.horizon = nyseDay(end)
}

// WithTimeout sets the deadline applied to each call to the service.
func (m *Market) WithTimeout(d time.Duration) *Market {
	if d > 0 {
		m.timeout = d
	}
	return m
}

// Bars fetches up to `lookback` bars for symbol ending on or before asOf.
//
// The SDK's GetBars range is [from, to] inclusive and the service
// interprets both as NYSE calendar dates, so the request is anchored on
// the NYSE calendar: `to` is the trading day of asOf, and `from` is the
// trading day `lookback` sessions earlier. The result is then trimmed to
// the most recent `lookback` bars.
//
// The returned bars are the adapter's own cached series, not a copy of
// it: a caller must not write to them.
func (m *Market) Bars(ctx context.Context, symbol string, lookback int, asOf time.Time) ([]order.Bar, error) {
	if m.client == nil {
		return nil, fmt.Errorf("market adapter: nil market-data client")
	}
	if lookback <= 0 {
		return nil, fmt.Errorf("market adapter: lookback must be > 0")
	}
	if symbol == "" {
		return nil, fmt.Errorf("market adapter: symbol is required")
	}

	from, to, err := m.windowFor(lookback, asOf)
	if err != nil {
		return nil, err
	}

	// With a horizon the adapter prefetches ahead of the session, so the
	// service is asked for a chunk of history rather than for one more
	// bar every day.
	fetchTo, err := m.prefetchEnd(to)
	if err != nil {
		return nil, err
	}

	bars, err := m.barsIn(ctx, symbol, from, fetchTo, to)
	if err != nil {
		return nil, err
	}

	// Trim to the most recent `lookback` bars at or before asOf.
	out := trimBars(bars, lookback, to)
	if len(out) == 0 {
		return nil, job.ErrNotFound
	}
	return out, nil
}

// BarsBatch fetches up to `lookback` bars for each of the symbols.
//
// The symbols share the window the calendar gives for `lookback`
// sessions ending on or before asOf, so they are asked for in one
// request rather than one request each.
//
// A symbol the service could not serve is left out of the map, as is
// one with less history than was asked for. A symbol the service
// reported an error for is logged.
//
// The returned bars are the adapter's own cached series, not a copy of
// it: a caller must not write to them.
func (m *Market) BarsBatch(ctx context.Context, symbols []string, lookback int, asOf time.Time) (map[string][]order.Bar, error) {
	if m.client == nil {
		return nil, fmt.Errorf("market adapter: nil market-data client")
	}
	if lookback <= 0 {
		return nil, fmt.Errorf("market adapter: lookback must be > 0")
	}
	if len(symbols) == 0 {
		return nil, fmt.Errorf("market adapter: symbols are required")
	}
	for _, symbol := range symbols {
		if symbol == "" {
			return nil, fmt.Errorf("market adapter: symbol is required")
		}
	}

	from, to, err := m.windowFor(lookback, asOf)
	if err != nil {
		return nil, err
	}

	// With a horizon, a symbol is fetched ahead of the session it was
	// asked for, so the service is asked once per chunk of history
	// rather than once per session. A series the service answered only
	// part of is asked for again, exactly as it is without a horizon:
	// the cache records what the service actually returned, not what was
	// asked for.
	fetchTo, err := m.prefetchEnd(to)
	if err != nil {
		return nil, err
	}

	// The symbols are grouped by the window they still need: one the
	// cache already covers needs no request, and the rest usually share
	// a single window.
	//
	// The coverage is read once for the whole batch rather than once
	// per symbol: a universe of hundreds of names is otherwise hundreds
	// of lock acquisitions for the same snapshot.
	m.mu.Lock()
	coverageBySymbol := make(map[string]*coverage, len(symbols))
	for _, symbol := range symbols {
		coverageBySymbol[symbol] = m.coverage[symbol]
	}
	m.mu.Unlock()

	groups := map[barWindow][]string{}
	var covered []string
	for _, symbol := range symbols {
		needFrom, needTo := neededWindowFor(coverageBySymbol[symbol], from, fetchTo)
		if needFrom.After(needTo) {
			covered = append(covered, symbol)
			continue
		}
		w := barWindow{from: needFrom, to: needTo}
		groups[w] = append(groups[w], symbol)
	}

	out := make(map[string][]order.Bar, len(symbols))
	for w, group := range groups {
		reqCtx, cancel := context.WithTimeout(ctx, m.batchTimeout(len(group)))
		resp, err := m.client.GetBarsBatch(reqCtx, group, w.from, w.to)
		cancel()
		if err != nil {
			return nil, err
		}
		// A symbol the service failed to serve is left out of the map,
		// and it is worth saying so: a caller cannot tell a symbol with
		// no history from one the service could not answer for.
		for _, e := range resp.Errors {
			m.log.Warn("market data service could not serve a symbol",
				"symbol", e.Ticker,
				"status", e.StatusCode,
				"detail", e.Detail,
			)
		}
		for _, r := range resp.Results {
			symbol := requestedSymbol(group, r.Ticker)
			if symbol == "" {
				continue
			}
			bars := m.store(symbol, toBars(symbol, r.Bars), w.from, w.to, to)
			trimmed := trimBars(bars, lookback, to)
			if len(trimmed) == 0 {
				continue
			}
			out[symbol] = trimmed
		}
	}

	// The symbols the cache already covers are served from it.
	m.mu.Lock()
	cachedBySymbol := make(map[string][]order.Bar, len(covered))
	for _, symbol := range covered {
		cachedBySymbol[symbol] = m.cache[symbol]
	}
	m.mu.Unlock()

	for _, symbol := range covered {
		trimmed := trimBars(cachedBySymbol[symbol], lookback, to)
		if len(trimmed) == 0 {
			continue
		}
		out[symbol] = trimmed
	}

	return out, nil
}

// barWindow is the range of dates a request covers.
type barWindow struct {
	from time.Time
	to   time.Time
}

// batchTimeout returns the deadline a batch of the given size is given.
//
// The deadline scales with the size of the batch: the service answers a
// batch by fetching its symbols a few at a time, so a batch of a whole
// universe needs more time than a single symbol's worth.
func (m *Market) batchTimeout(size int) time.Duration {
	d := m.timeout * time.Duration(size)
	if d > maxBatchTimeout {
		return maxBatchTimeout
	}
	return d
}

// requestedSymbol finds the symbol the caller asked for that the
// service answered under its own spelling of the ticker.
func requestedSymbol(group []string, ticker string) string {
	for _, symbol := range group {
		if strings.EqualFold(symbol, ticker) {
			return symbol
		}
	}
	return ""
}

// Bar returns the bar for a symbol on the given date.
//
// It is the fill model's view of the market, and it reads the same
// cached series the strategy reads, so the two can never disagree
// about a price.
func (m *Market) Bar(symbol string, date time.Time) (order.Bar, bool) {
	if m.client == nil || symbol == "" {
		return order.Bar{}, false
	}

	day := nyseDay(date)

	m.mu.Lock()
	cached := m.cache[symbol]
	m.mu.Unlock()

	if bar, ok := barOn(cached, day); ok {
		return bar, true
	}

	// The bar is not cached. Fetch a window around the date and look
	// again.
	from := day.AddDate(0, 0, -10)
	ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
	defer cancel()
	bars, err := m.barsIn(ctx, symbol, from, day, day)
	if err != nil {
		return order.Bar{}, false
	}
	return barOn(bars, day)
}

// MinuteBars returns the one-minute bars for a symbol on the given
// date, oldest first.
//
// It is the fill model's view of the intraday session. The bars are
// cached, because the fill model may ask about the same session more
// than once. A source that cannot serve intraday bars, and a session
// the service has no bars for or could not serve, reports false.
func (m *Market) MinuteBars(symbol string, date time.Time) ([]order.Bar, bool) {
	if m.client == nil || symbol == "" {
		return nil, false
	}
	src, ok := m.client.(IntradayMarketSource)
	if !ok {
		return nil, false
	}

	day := nyseDay(date)
	key := minuteKey{symbol: symbol, date: day.Format("2006-01-02")}

	m.mu.Lock()
	cached, found := m.minuteCache[key]
	m.mu.Unlock()
	if found {
		return cached, len(cached) > 0
	}

	ctx, cancel := context.WithTimeout(context.Background(), m.timeout)
	defer cancel()
	resp, err := src.GetBarsWithInterval(ctx, symbol, day, day, "1m")
	if err != nil {
		return nil, false
	}

	bars := toBars(symbol, resp.Bars)
	out := make([]order.Bar, 0, len(bars))
	for _, b := range bars {
		if sameDay(b.Timestamp, day) {
			out = append(out, b)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Timestamp.Before(out[j].Timestamp)
	})

	m.mu.Lock()
	m.minuteCache[key] = out
	m.mu.Unlock()
	return out, len(out) > 0
}

// barsIn returns the cached bars for a symbol, fetching whatever is
// missing.
//
// The caller must not hold the lock.
//
// `session` is the session the request is anchored on. A request that
// reaches beyond it asks for days after the session, which the service
// has settled already, so its answer is final even when it holds no
// bar.
func (m *Market) barsIn(ctx context.Context, symbol string, from, to, session time.Time) ([]order.Bar, error) {
	// Only the part of the window the service has not already been
	// asked about is fetched. A backtest advancing one day at a time
	// therefore costs one bar per day rather than a whole window.
	needFrom, needTo := m.neededWindow(symbol, from, to)

	var fetched []order.Bar
	if !needFrom.After(needTo) {
		ctx, cancel := context.WithTimeout(ctx, m.timeout)
		defer cancel()

		resp, err := m.client.GetBars(ctx, symbol, needFrom, needTo)
		if err != nil {
			return nil, err
		}
		fetched = toBars(symbol, resp.Bars)
	}

	return m.store(symbol, fetched, needFrom, needTo, session), nil
}

// neededWindow returns the range that still has to be fetched for a
// symbol: the part of [from, to] the service has not answered for
// yet.
//
// A range whose start is after its end means the cache covers the
// window already and nothing has to be fetched.
func (m *Market) neededWindow(symbol string, from, to time.Time) (time.Time, time.Time) {
	m.mu.Lock()
	entry := m.coverage[symbol]
	m.mu.Unlock()
	return neededWindowFor(entry, from, to)
}

// neededWindowFor computes the missing part of a window from an
// already-read coverage entry, so a batch can read coverage once and
// answer every symbol without taking the lock again.
func neededWindowFor(entry *coverage, from, to time.Time) (time.Time, time.Time) {
	switch {
	case entry == nil:
		// Nothing cached.
		return from, to
	case !entry.from.After(from) && !entry.to.Before(to):
		// The service has already answered for this whole window.
		return to.AddDate(0, 0, 1), to
	case entry.from.After(from) && entry.to.Before(to):
		// The window straddles the cache: refetch it whole.
		return from, to
	case entry.from.After(from):
		// The request reaches further back than the cache does.
		return from, entry.from.AddDate(0, 0, -1)
	default:
		// The cache covers the start of the window; only the tail is
		// missing.
		return entry.to.AddDate(0, 0, 1), to
	}
}

// store merges the freshly fetched bars into the cache for a symbol and
// returns the merged series.
//
// The read of the cache, the merge and the write-back happen under the
// lock, so two callers fetching the same symbol at the same time cannot
// lose each other's bars. The merge is pure work on the bars in hand,
// so holding the lock across it costs nothing and keeps the update
// atomic.
//
// `needTo` is the end of the range that was asked for and `session` the
// session the request was anchored on.
func (m *Market) store(symbol string, fetched []order.Bar, needFrom, needTo, session time.Time) []order.Bar {
	m.mu.Lock()
	defer m.mu.Unlock()

	cached, entry := m.cache[symbol], m.coverage[symbol]

	merged := mergeBars(cached, fetched)

	m.cache[symbol] = merged

	// A symbol whose history stops before the session has no bar for
	// the session, even though the request reached past it into settled
	// dates. Recording the range keeps every later session - and every
	// mark-to-market pass - from asking for it again.
	lastAtOrAfterSession := false
	if len(fetched) > 0 {
		sy, sm, sd := session.Date()
		lastAtOrAfterSession = compareDay(fetched[len(fetched)-1].Timestamp, sy, sm, sd) >= 0
	}

	// The covered range ends at the last bar the service actually
	// returned, not at the end of the request. A session whose bar has
	// not been published yet is then still outstanding, and the next
	// request asks for it again.
	switch {
	case len(fetched) > 0 && !lastAtOrAfterSession && needTo.After(session):
		// The service was asked past the session and returned no bar
		// from the session on: the symbol stopped trading (or has no
		// data for the session). The range is recorded so it is not
		// asked for again; the range beyond it is asked for once the
		// window reaches it.
		m.coverage[symbol] = mergeCoverage(entry, needFrom, needTo)
	case len(fetched) > 0:
		m.coverage[symbol] = mergeCoverage(entry, needFrom, fetched[len(fetched)-1].Timestamp)
	case needTo.After(session):
		// The service has answered for a range that reaches beyond the
		// session and holds no bar for this symbol: the symbol has not
		// started trading yet. The range is recorded so it is not asked
		// for again. The range beyond it is asked for once the window
		// reaches it, so the first bar is still found.
		m.coverage[symbol] = mergeCoverage(entry, needFrom, needTo)
	case len(cached) > 0 && entry != nil:
		// The service had nothing new; leave the coverage as it was.
		m.coverage[symbol] = entry
	}
	// Otherwise nothing is recorded: the range has not been answered
	// for, and the next request has to try again.

	return merged
}

// toBars converts the service's bars into the framework's.
func toBars(symbol string, bars []marketdata.Bar) []order.Bar {
	out := make([]order.Bar, 0, len(bars))
	for _, b := range bars {
		out = append(out, order.Bar{
			Symbol: symbol,
			// The service stamps daily bars at NYSE midnight, so
			// the bar's calendar date is its trading day.
			Timestamp: time.UnixMilli(b.Timestamp).In(clock.NYSE),
			Open:      b.Open,
			High:      b.High,
			Low:       b.Low,
			Close:     b.Close,
			Volume:    b.Volume,
		})
	}
	return out
}

// trimBars returns the most recent `lookback` bars at or before `to`.
//
// The bars of a session are the bars dated that session: a daily bar's
// timestamp marks a day, it is not an instant within it. The comparison
// is therefore on the calendar date, the same rule the bar lookup
// uses, so the series a strategy reads and the price a fill happens at
// always agree on which session a bar belongs to.
//
// The result is a window onto bars, not a copy of them: a caller must
// not write to the bars it is given.
func trimBars(bars []order.Bar, lookback int, to time.Time) []order.Bar {
	toY, toM, toD := to.Date()
	end := len(bars)
	for end > 0 && compareDay(bars[end-1].Timestamp, toY, toM, toD) > 0 {
		end--
	}
	if end == 0 {
		return nil
	}
	start := end - lookback
	if start < 0 {
		start = 0
	}
	return bars[start:end:end]
}

// coverage records the range of dates the service has been asked
// about for a symbol.
//
// The range matters as much as the bars: the service may hold no bar
// for a date - before the data starts, say - and without knowing that
// the adapter would ask for the same empty stretch again and again.
type coverage struct {
	from time.Time
	to   time.Time
}

// mergeCoverage widens the covered range to include a fetched one.
func mergeCoverage(c *coverage, from, to time.Time) *coverage {
	if c == nil {
		return &coverage{from: from, to: to}
	}
	out := *c
	if from.Before(out.from) {
		out.from = from
	}
	if to.After(out.to) {
		out.to = to
	}
	return &out
}

// mergeBars combines two sorted series into one, dropping duplicates.
func mergeBars(a, b []order.Bar) []order.Bar {
	out := make([]order.Bar, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Timestamp.Before(out[j].Timestamp)
	})

	deduped := out[:0]
	for i, bar := range out {
		if i > 0 && bar.Timestamp.Equal(out[i-1].Timestamp) {
			// A later copy wins: the freshly fetched bar is the more
			// current of the two.
			deduped[len(deduped)-1] = bar
			continue
		}
		deduped = append(deduped, bar)
	}
	return deduped
}

// barOn finds the bar for a date in a sorted series.
func barOn(bars []order.Bar, day time.Time) (order.Bar, bool) {
	dy, dm, dd := day.Date()
	idx := sort.Search(len(bars), func(i int) bool {
		return compareDay(bars[i].Timestamp, dy, dm, dd) >= 0
	})
	if idx < len(bars) && compareDay(bars[idx].Timestamp, dy, dm, dd) == 0 {
		return bars[idx], true
	}
	return order.Bar{}, false
}

// compareDay compares the calendar date of t with the date (y, m, d).
// It returns a negative number, zero or a positive number following the
// usual comparison convention.
func compareDay(t time.Time, y int, m time.Month, d int) int {
	ty, tm, td := t.Date()
	switch {
	case ty != y:
		if ty < y {
			return -1
		}
		return 1
	case tm != m:
		if tm < m {
			return -1
		}
		return 1
	case td != d:
		if td < d {
			return -1
		}
		return 1
	default:
		return 0
	}
}

// sameDay reports whether two times fall on the same calendar date.
func sameDay(a, b time.Time) bool {
	by, bm, bd := b.Date()
	return compareDay(a, by, bm, bd) == 0
}

// nyseDay returns midnight of the given date on the NYSE calendar.
func nyseDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, clock.NYSE)
}

// windowMargin is how many extra sessions the request window reaches
// back beyond the ones asked for.
//
// The most recent session's bar may not be published yet - the service
// publishes a session's bar once it has closed - so the window has to
// reach a little further back to be sure of finding the requested
// number of bars.
const windowMargin = 5

// windowFor returns the calendar range covering `lookback` trading
// days ending on or before asOf.
//
// The window is computed with the trading calendar rather than a
// day-count estimate, so a request for 20 bars asks for about 20
// sessions' worth of range rather than a fixed multiple of it.
func (m *Market) windowFor(lookback int, asOf time.Time) (from, to time.Time, err error) {
	if m.calendar == nil {
		return time.Time{}, time.Time{}, fmt.Errorf("market adapter: nil calendar provider")
	}

	to = nyseDay(asOf)

	want := lookback + windowMargin
	candidate := to
	count := 0
	for i := 0; i < want*3+30; i++ {
		trading, err := m.calendar.TradingDay(candidate)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("market adapter: calendar: %w", err)
		}
		if trading {
			count++
			if count == want {
				break
			}
		}
		candidate = candidate.AddDate(0, 0, -1)
	}
	return candidate, to, nil
}

// prefetchEnd returns the last date the adapter asks the service for.
//
// Without a horizon there is nothing to prefetch: the adapter asks for
// the session it was asked about and no further.
//
// With a horizon it is the end of the chunk the session falls in,
// capped by the horizon. The chunk is what the cache is asked to cover,
// and every request inside the same chunk asks for the same window, so
// the service is asked once per chunk rather than once per session.
//
// The window is wider than the session, and the service applies the
// corporate actions that fall inside the window it was asked for. The
// bars of a chunk are therefore adjusted as of the chunk's end: they
// are adjusted together, so the series is continuous within a chunk,
// and a chunk boundary is the one place a price can step.
func (m *Market) prefetchEnd(to time.Time) (time.Time, error) {
	// The horizon is read under the lock, and the lock is released
	// again before the calendar is asked: the walk back to a trading
	// day is I/O, and the lock is not held across it.
	m.mu.Lock()
	horizon := m.horizon
	m.mu.Unlock()

	if !horizon.After(to) {
		return to, nil
	}

	end := horizon
	if chunk := chunkEnd(to, prefetchChunkDays); chunk.Before(end) {
		end = chunk
	}

	// The end of a chunk has to be a session: the service has no bar
	// for a date the exchange did not trade on, and the adapter would
	// then ask for that one date again on every day of the chunk.
	end, err := m.lastTradingDay(end)
	if err != nil {
		return time.Time{}, err
	}
	if end.Before(to) {
		return to, nil
	}
	return end, nil
}

// lastTradingDay returns the last trading day on or before the given
// date.
//
// It walks back a session at a time, so a date the calendar cannot
// answer for is not walked back forever.
func (m *Market) lastTradingDay(at time.Time) (time.Time, error) {
	if m.calendar == nil {
		return time.Time{}, fmt.Errorf("market adapter: nil calendar provider")
	}
	for i := 0; i < 14; i++ {
		trading, err := m.calendar.TradingDay(at)
		if err != nil {
			return time.Time{}, fmt.Errorf("market adapter: calendar: %w", err)
		}
		if trading {
			return at, nil
		}
		at = at.AddDate(0, 0, -1)
	}
	return at, nil
}

// chunkEnd returns the last date of the chunk that contains the given
// date.
//
// The chunks are fixed: each one is chunkDays calendar days long,
// counted from the Unix epoch. Every request made inside the same
// chunk therefore asks the service for the same window, which is what
// lets one request cover a whole chunk instead of the adapter chasing
// the request forward one session at a time.
func chunkEnd(at time.Time, chunkDays int) time.Time {
	if chunkDays <= 0 {
		return at
	}
	y, m, d := at.Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / secondsPerDay
	end := (day/int64(chunkDays) + 1) * int64(chunkDays)
	last := time.Unix((end-1)*secondsPerDay, 0).UTC()
	y, m, d = last.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, clock.NYSE)
}

// Universe is the subset of marketdata.Client functionality the
// constituents adapter needs.
type Universe interface {
	GetConstituents(ctx context.Context, symbol string, date time.Time) (*marketdata.ConstituentResponse, error)
	GetConstituentsRange(ctx context.Context, symbol string, from, to time.Time) (*marketdata.ConstituentRangeResponse, error)
}

// constituentsLookbackDays bounds how far back the adapter searches for
// a snapshot when the requested date has none. The service refreshes
// snapshots daily at 8:30 ET and backfills gaps over a 7-day window, so
// a short walk finds the nearest available snapshot.
const constituentsLookbackDays = 7

// Constituents adapts the market-data-service SDK to the framework's
// universe.Client interface.
//
// The service stores one snapshot per calendar day. A date without a
// snapshot is resolved by walking backwards to the most recent one.
// That matches the "most recent snapshot at or before asOf" rule the
// in-memory StaticConstituents implements, so both sources agree on
// semantics.
//
// With a horizon - which a backtest sets - the adapter asks the service
// for a chunk of snapshot dates at a time and answers from its cache,
// rather than asking for one date on every session.
type Constituents struct {
	client Universe

	mu        sync.Mutex
	horizon   time.Time
	snapshots map[string]map[string][]string // etf -> YYYY-MM-DD -> tickers
	covered   map[string][]barWindow         // etf -> ranges the service answered
}

func NewConstituents(c Universe) *Constituents {
	return &Constituents{
		client:    c,
		snapshots: map[string]map[string][]string{},
		covered:   map[string][]barWindow{},
	}
}

// WithHorizon sets the last date the adapter prefetches constituents
// for, and returns the adapter.
func (c *Constituents) WithHorizon(end time.Time) *Constituents {
	c.SetHorizon(end)
	return c
}

// SetHorizon sets the last date the adapter prefetches constituents for.
//
// A backtest knows the day it runs to. With a horizon the adapter asks
// the service for snapshots a chunk of dates at a time and answers from
// its cache, rather than asking for one date on every session.
//
// The horizon does not shorten the answer: a read only sees snapshots
// dated on or before the date it asks about.
func (c *Constituents) SetHorizon(end time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if end.IsZero() {
		c.horizon = time.Time{}
		return
	}
	c.horizon = nyseDay(end)
}

// Constituents returns the constituents of an ETF as of the given date.
//
// The date is the day the snapshot was published, not the session the
// caller is trading: the service refreshes snapshots at 08:30 ET, so
// today's holdings are public before the open and there is nothing to
// look ahead to.
func (c *Constituents) Constituents(ctx context.Context, etfSymbol string, asOf time.Time) ([]string, error) {
	if c.client == nil {
		return nil, fmt.Errorf("constituents adapter: nil market-data client")
	}
	if etfSymbol == "" {
		return nil, fmt.Errorf("constituents adapter: etf symbol required")
	}

	// The service keys snapshots by NYSE calendar date.
	day := nyseDay(asOf)

	c.mu.Lock()
	horizon := c.horizon
	c.mu.Unlock()

	if !horizon.IsZero() && !horizon.Before(day) {
		return c.constituentsPrefetched(ctx, etfSymbol, day, horizon)
	}
	return c.constituentsWalkBack(ctx, etfSymbol, day)
}

// constituentsWalkBack resolves a snapshot from the requested date
// backwards, one date at a time.
func (c *Constituents) constituentsWalkBack(ctx context.Context, etfSymbol string, day time.Time) ([]string, error) {
	date := day
	for i := 0; i <= constituentsLookbackDays; i++ {
		key := date.Format("2006-01-02")

		c.mu.Lock()
		cached, ok := c.snapshots[etfSymbol][key]
		c.mu.Unlock()
		if ok {
			return cloneTickers(cached), nil
		}

		resp, err := c.client.GetConstituents(ctx, etfSymbol, date)
		if err == nil {
			tickers := cleanTickers(resp.Constituents)
			c.mu.Lock()
			c.storeSnapshotLocked(etfSymbol, key, tickers)
			c.mu.Unlock()
			return cloneTickers(tickers), nil
		}
		if !isMissingSnapshot(err) {
			return nil, err
		}
		date = date.AddDate(0, 0, -1)
	}
	return nil, job.ErrNotFound
}

// constituentsPrefetched answers from the cache, fetching a chunk of
// snapshot dates when the requested window is not covered yet.
func (c *Constituents) constituentsPrefetched(ctx context.Context, etfSymbol string, day, horizon time.Time) ([]string, error) {
	from := day.AddDate(0, 0, -constituentsLookbackDays)
	to := chunkEnd(day, prefetchChunkDays)
	if to.After(horizon) {
		to = horizon
	}

	c.mu.Lock()
	if tickers, ok := c.lookupLocked(etfSymbol, day); ok {
		c.mu.Unlock()
		return cloneTickers(tickers), nil
	}
	if windowCovered(c.covered[etfSymbol], from, day) {
		c.mu.Unlock()
		return nil, job.ErrNotFound
	}
	c.mu.Unlock()

	resp, err := c.client.GetConstituentsRange(ctx, etfSymbol, from, to)
	if err != nil {
		if isMissingSnapshot(err) {
			c.mu.Lock()
			c.coverLocked(etfSymbol, from, to)
			c.mu.Unlock()
			return nil, job.ErrNotFound
		}
		return nil, err
	}

	c.mu.Lock()
	for _, snap := range resp.Snapshots {
		if snap.Date == "" {
			continue
		}
		c.storeSnapshotLocked(etfSymbol, snap.Date, cleanTickers(snap.Constituents))
	}
	c.coverLocked(etfSymbol, from, to)
	tickers, ok := c.lookupLocked(etfSymbol, day)
	c.mu.Unlock()

	if !ok {
		return nil, job.ErrNotFound
	}
	return cloneTickers(tickers), nil
}

// lookupLocked returns the most recent snapshot at or before day, within
// the lookback window. It is called with the lock held.
func (c *Constituents) lookupLocked(etfSymbol string, day time.Time) ([]string, bool) {
	byDate := c.snapshots[etfSymbol]
	if byDate == nil {
		return nil, false
	}
	for i := 0; i <= constituentsLookbackDays; i++ {
		key := day.AddDate(0, 0, -i).Format("2006-01-02")
		if tickers, ok := byDate[key]; ok {
			return tickers, true
		}
	}
	return nil, false
}

// storeSnapshotLocked records one snapshot. It is called with the lock
// held.
func (c *Constituents) storeSnapshotLocked(etfSymbol, key string, tickers []string) {
	byDate := c.snapshots[etfSymbol]
	if byDate == nil {
		byDate = map[string][]string{}
		c.snapshots[etfSymbol] = byDate
	}
	byDate[key] = tickers
}

// coverLocked records that the service has answered for the date range.
// It is called with the lock held.
func (c *Constituents) coverLocked(etfSymbol string, from, to time.Time) {
	if from.After(to) {
		return
	}
	ranges := append(c.covered[etfSymbol], barWindow{from: from, to: to})
	sort.Slice(ranges, func(i, j int) bool {
		return ranges[i].from.Before(ranges[j].from)
	})
	merged := ranges[:0]
	for _, w := range ranges {
		if n := len(merged); n > 0 && !w.from.After(merged[n-1].to.AddDate(0, 0, 1)) {
			if w.to.After(merged[n-1].to) {
				merged[n-1].to = w.to
			}
			continue
		}
		merged = append(merged, w)
	}
	c.covered[etfSymbol] = merged
}

// windowCovered reports whether a covered range holds the whole window.
func windowCovered(ranges []barWindow, from, to time.Time) bool {
	for _, w := range ranges {
		if !w.from.After(from) && !w.to.Before(to) {
			return true
		}
	}
	return false
}

// cleanTickers drops empty ticker symbols from a service answer.
func cleanTickers(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, ticker := range raw {
		if ticker == "" {
			continue
		}
		out = append(out, ticker)
	}
	return out
}

// cloneTickers returns a copy the caller may keep.
func cloneTickers(tickers []string) []string {
	out := make([]string, len(tickers))
	copy(out, tickers)
	return out
}

// isMissingSnapshot reports whether err means the service holds no
// snapshot for the requested date, as opposed to a rejected request.
//
// The SDK folds HTTP status codes into a plain error, so the 404 is
// recognizable either by the service's message or, when the response
// body isn't decodable, by the bare status. A different error - an
// unsupported symbol, say - is returned to the caller unchanged.
func isMissingSnapshot(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "No constituents snapshot") ||
		strings.Contains(msg, "status: 404")
}
