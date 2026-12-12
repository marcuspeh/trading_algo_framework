package clients_test

import (
	"context"
	"sync"
	"testing"
	"time"

	marketdata "github.com/marcuspeh/market-data-service/sdk/go"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/clock"
)

// racingService answers the market-data service for many callers at
// once.
//
// The callers are held at a barrier until the expected number of them
// has arrived, and are then let go together. That is the schedule a
// lost update needs: every caller is in flight, and their merges into
// the cache overlap.
type racingService struct {
	dates []time.Time
	wait  int

	mu       sync.Mutex
	arrived  int
	requests int
	gate     chan struct{}
}

func newRacingService(dates []time.Time, wait int) *racingService {
	return &racingService{dates: dates, wait: wait, gate: make(chan struct{})}
}

// GetBars serves the sessions inside the requested window.
func (s *racingService) GetBars(ctx context.Context, ticker string, from, to time.Time) (*marketdata.BarsResponse, error) {
	s.mu.Lock()
	s.requests++
	s.arrived++
	arrived := s.arrived
	s.mu.Unlock()

	if s.wait > 0 {
		if arrived == s.wait {
			close(s.gate)
		}
		select {
		case <-s.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	bars := []marketdata.Bar{}
	for _, d := range s.dates {
		if dayNumber(d) < dayNumber(from) || dayNumber(d) > dayNumber(to) {
			continue
		}
		bars = append(bars, marketdata.Bar{
			Ticker:    ticker,
			Timestamp: clock.NYSEStartOfDay(d).UnixMilli(),
			Open:      100, High: 110, Low: 90, Close: 105, Volume: 1000,
		})
	}
	return &marketdata.BarsResponse{Ticker: ticker, Bars: bars}, nil
}

// GetBarsBatch is not used by these tests.
func (s *racingService) GetBarsBatch(ctx context.Context, symbols []string, from, to time.Time) (*marketdata.BatchBarsResponse, error) {
	return &marketdata.BatchBarsResponse{}, nil
}

// GetConstituents is not used by these tests.
func (s *racingService) GetConstituents(ctx context.Context, symbol string, date time.Time) (*marketdata.ConstituentResponse, error) {
	return &marketdata.ConstituentResponse{}, nil
}

func (s *racingService) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// dayNumber returns the calendar date of t as a number of days, so two
// dates can be compared without their locations getting in the way.
func dayNumber(t time.Time) int64 {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
}

// everyDayCalendar says every day is a session, so a test can lay out
// as many windows of its own as it needs.
func everyDayCalendar() calendar.Provider {
	return calendar.WithTradingDayFunc(published.New(), func(time.Time) bool { return true })
}

// Callers fetching the same symbol at the same time must not lose each
// other's bars.
//
// The cache is merged under one lock, so the series that comes out of
// the concurrent fetches holds every bar that was fetched, and the
// sessions it covers are not asked for a second time.
//
// Each caller asks for a window of its own, so a bar that goes missing
// cannot have been fetched by another caller.
func TestMarket_ConcurrentFetchesOfOneSymbolKeepEveryBar(t *testing.T) {
	const (
		callers  = 16
		lookback = 200
		// The window of a caller reaches `windowMargin` sessions
		// further back than the bars it asked for.
		window = lookback + 5
	)

	base := time.Date(2024, 1, 1, 0, 0, 0, 0, clock.NYSE)
	dates := []time.Time{}
	// The service holds the days before the first window too: the
	// window of a caller reaches further back than the session it was
	// asked about.
	for i := -window; i <= callers*window; i++ {
		dates = append(dates, base.AddDate(0, 0, i))
	}

	svc := newRacingService(dates, callers)
	m := clients.NewMarket(svc, everyDayCalendar())

	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			asOf := base.AddDate(0, 0, i*window)
			if _, err := m.Bars(context.Background(), "AAPL", lookback, asOf); err != nil {
				t.Errorf("caller %d: err=%v", i, err)
			}
		}(i)
	}
	wg.Wait()

	// Every session the callers asked for is in the cache.
	for i := 0; i < callers; i++ {
		asOf := base.AddDate(0, 0, i*window)
		for d := asOf.AddDate(0, 0, -(window - 1)); !d.After(asOf); d = d.AddDate(0, 0, 1) {
			if _, ok := m.Bar("AAPL", d); !ok {
				t.Errorf("the bar of %s was lost", d.Format("2006-01-02"))
			}
		}
	}

	// And none of them was fetched twice: the cache covered them.
	if got := svc.requestCount(); got != callers {
		t.Errorf("the service was asked %d times, want %d", got, callers)
	}
}

// The horizon can be set while the adapter is fetching.
//
// The adapter reads the horizon under the same lock it writes it with,
// so the two cannot tear.
func TestMarket_HorizonCanBeSetWhileBarsAreFetched(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, clock.NYSE)
	dates := []time.Time{}
	for i := 0; i < 40; i++ {
		dates = append(dates, base.AddDate(0, 0, i))
	}

	svc := newRacingService(dates, 0)
	m := clients.NewMarket(svc, everyDayCalendar())

	// The two run side by side: one sets the horizon over and over,
	// the other fetches bars while it does.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200000; i++ {
			m.SetHorizon(dates[len(dates)-1])
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if _, err := m.Bars(context.Background(), "AAPL", 3, dates[30]); err != nil {
				t.Errorf("err=%v", err)
				return
			}
		}
	}()
	wg.Wait()
}
