package clients_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	marketdata "github.com/marcuspeh/market-data-service/sdk/go"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/job"
	"github.com/marcuspeh/trading-framework/order"
)

// ipoService answers the market-data service for a symbol that has no
// bars before it starts trading.
//
// It counts the requests it is given, so a test can see how often the
// adapter asks the service for the same range.
type ipoService struct {
	dates []time.Time

	// stopped holds the last session a symbol traded on, for a symbol
	// whose history ends before the simulated sessions.
	stopped map[string]time.Time

	mu    sync.Mutex
	calls int
}

// GetBars serves the sessions inside the requested window.
func (s *ipoService) GetBars(ctx context.Context, ticker string, from, to time.Time) (*marketdata.BarsResponse, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return &marketdata.BarsResponse{Ticker: ticker, Bars: s.bars(ticker, from, to)}, nil
}

// GetBarsBatch serves the sessions inside the requested window for
// every symbol of the batch.
func (s *ipoService) GetBarsBatch(ctx context.Context, symbols []string, from, to time.Time) (*marketdata.BatchBarsResponse, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	resp := &marketdata.BatchBarsResponse{}
	for _, symbol := range symbols {
		resp.Results = append(resp.Results, marketdata.BarsResponse{
			Ticker: symbol,
			Bars:   s.bars(symbol, from, to),
		})
	}
	return resp, nil
}

// GetConstituents is not used by these tests.
func (s *ipoService) GetConstituents(ctx context.Context, symbol string, date time.Time) (*marketdata.ConstituentResponse, error) {
	return &marketdata.ConstituentResponse{}, nil
}

// bars returns the bar of every session the service holds inside the
// requested window.
func (s *ipoService) bars(ticker string, from, to time.Time) []marketdata.Bar {
	out := []marketdata.Bar{}
	last, ok := s.stopped[ticker]
	for _, d := range s.dates {
		if dayNumber(d) < dayNumber(from) || dayNumber(d) > dayNumber(to) {
			continue
		}
		if ok && dayNumber(d) > dayNumber(last) {
			continue
		}
		out = append(out, marketdata.Bar{
			Ticker:    ticker,
			Timestamp: clock.NYSEStartOfDay(d).UnixMilli(),
			Open:      100, High: 110, Low: 90, Close: 105, Volume: 1000,
		})
	}
	return out
}

// callCount returns how many times the service was asked.
func (s *ipoService) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// A symbol the service holds no bar for yet must not be asked for the
// same chunk of history on every session.
//
// The service answers with no bars at all until the symbol starts
// trading. The adapter asked for the whole chunk again on every session
// of it, which cost one request per session for a name that had
// nothing to say.
func TestMarket_APreIPOSymbolIsNotAskedForOnEverySession(t *testing.T) {
	svc := &ipoService{}
	m := clients.NewMarket(svc, everyDayCalendar()).
		WithHorizon(time.Date(2030, 1, 1, 0, 0, 0, 0, clock.NYSE))

	// The sessions of one chunk of history.
	start := time.Date(2024, 2, 20, 0, 0, 0, 0, clock.NYSE)
	for i := 0; i < 25; i++ {
		asOf := start.AddDate(0, 0, i)
		if _, err := m.BarsBatch(context.Background(), []string{"IPO"}, 5, asOf); err != nil {
			t.Fatalf("%s: err=%v", asOf.Format("2006-01-02"), err)
		}
	}

	if got := svc.callCount(); got != 1 {
		t.Errorf("the service was asked %d times for 25 sessions of one chunk, want 1", got)
	}
}

// A symbol whose history ends must not be asked for the same chunk of
// history on every session.
//
// An acquired, renamed or delisted name has bars that stop before the
// session. The adapter used to treat everything past its last bar as
// unanswered, and asked the service for it again on every session - and
// on every mark-to-market slot when the name was held.
func TestMarket_ASymbolThatStoppedTradingIsNotAskedForOnEverySession(t *testing.T) {
	last := time.Date(2024, 1, 10, 0, 0, 0, 0, clock.NYSE)
	dates := []time.Time{}
	for d := time.Date(2024, 1, 2, 0, 0, 0, 0, clock.NYSE); !d.After(last); d = d.AddDate(0, 0, 1) {
		dates = append(dates, d)
	}

	svc := &ipoService{dates: dates, stopped: map[string]time.Time{"OLD": last}}
	m := clients.NewMarket(svc, everyDayCalendar()).
		WithHorizon(time.Date(2030, 1, 1, 0, 0, 0, 0, clock.NYSE))

	start := last.AddDate(0, 0, 1)
	for i := 0; i < 25; i++ {
		asOf := start.AddDate(0, 0, i)
		if _, err := m.BarsBatch(context.Background(), []string{"OLD"}, 5, asOf); err != nil {
			t.Fatalf("%s: err=%v", asOf.Format("2006-01-02"), err)
		}
	}

	if got := svc.callCount(); got != 1 {
		t.Errorf("the service was asked %d times for 25 sessions of one chunk, want 1", got)
	}
}

// A symbol that starts trading partway through the run is still found.
//
// The range the service answered with no bar at all has to be asked for
// again once the window reaches beyond it: the first bar of the symbol
// lives there, and a range that was recorded as covered is never asked
// for again.
func TestMarket_APreIPOSymbolIsFoundWhenItStartsTrading(t *testing.T) {
	ipo := time.Date(2024, 3, 20, 0, 0, 0, 0, clock.NYSE)
	dates := []time.Time{}
	for d := ipo; !d.After(time.Date(2024, 12, 31, 0, 0, 0, 0, clock.NYSE)); d = d.AddDate(0, 0, 1) {
		dates = append(dates, d)
	}

	svc := &ipoService{dates: dates}
	m := clients.NewMarket(svc, everyDayCalendar()).
		WithHorizon(time.Date(2030, 1, 1, 0, 0, 0, 0, clock.NYSE))

	start := time.Date(2024, 2, 20, 0, 0, 0, 0, clock.NYSE)
	var atIPO []order.Bar
	for i := 0; i < 30; i++ {
		asOf := start.AddDate(0, 0, i)
		bars, err := m.Bars(context.Background(), "IPO", 5, asOf)
		if err != nil && !errors.Is(err, job.ErrNotFound) {
			t.Fatalf("%s: err=%v", asOf.Format("2006-01-02"), err)
		}
		if asOf.Equal(ipo) {
			atIPO = bars
		}
	}

	// The bar of the session the symbol started trading on is served.
	if len(atIPO) != 1 {
		t.Fatalf("got %d bars on the session the symbol started trading, want 1", len(atIPO))
	}
	if got := atIPO[0].Timestamp.Format("2006-01-02"); got != "2024-03-20" {
		t.Errorf("the bar is %s, want 2024-03-20", got)
	}

	// And the service was asked once per chunk of history, not once per
	// session: the run crosses one chunk boundary.
	if got := svc.callCount(); got != 2 {
		t.Errorf("the service was asked %d times for 30 sessions, want 2", got)
	}
}
