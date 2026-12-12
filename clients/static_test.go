package clients_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/job"
)

// A snapshot dated the same calendar day as the query is served even
// when the query carries a positive UTC offset.
//
// Snapshot dates are calendar dates, so a query made early in the day
// in a zone ahead of UTC is still on that day, even though the instant
// it names precedes the day's start in UTC.
func TestStaticConstituents_ServesASnapshotFromTheSameCalendarDay(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*60*60)
	now := time.Now().In(zone)
	day := now.Format("2006-01-02")

	u := clients.NewStaticConstituents(map[string]map[string][]string{
		"SPY": {day: {"AAPL", "MSFT"}},
	})

	// Early in the day, so in UTC the instant still names the day before.
	asOf := time.Date(now.Year(), now.Month(), now.Day(), 0, 30, 0, 0, zone)

	syms, err := u.Constituents(context.Background(), "SPY", asOf)
	if err != nil {
		t.Fatalf("Constituents(%s): %v", asOf, err)
	}
	if len(syms) != 2 || syms[0] != "AAPL" || syms[1] != "MSFT" {
		t.Fatalf("Constituents(%s) = %v, want [AAPL MSFT]", asOf, syms)
	}
}

// A snapshot dated after the query is not served, whichever zone the
// query carries.
func TestStaticConstituents_SkipsASnapshotDatedAfterTheQuery(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*60*60)
	now := time.Now().In(zone)
	tomorrow := now.AddDate(0, 0, 1).Format("2006-01-02")

	u := clients.NewStaticConstituents(map[string]map[string][]string{
		"SPY": {tomorrow: {"AAPL"}},
	})

	asOf := time.Date(now.Year(), now.Month(), now.Day(), 0, 30, 0, 0, zone)

	_, err := u.Constituents(context.Background(), "SPY", asOf)
	if !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("err = %v, want job.ErrNotFound", err)
	}
}
