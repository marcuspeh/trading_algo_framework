package clients_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/job"
)

func TestFixedUniverse_ServesTheSameSymbolsForEveryETFAndDate(t *testing.T) {
	u := clients.NewFixedUniverse([]string{"SPY", "QQQ"})

	for _, etf := range []string{"SPY", "QQQ", ""} {
		for _, asOf := range []time.Time{
			time.Date(2018, 1, 2, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		} {
			syms, err := u.Constituents(context.Background(), etf, asOf)
			if err != nil {
				t.Fatalf("Constituents(%q, %s): %v", etf, asOf, err)
			}
			if len(syms) != 2 || syms[0] != "SPY" || syms[1] != "QQQ" {
				t.Fatalf("Constituents(%q, %s) = %v, want [SPY QQQ]", etf, asOf, syms)
			}
		}
	}
}

func TestFixedUniverse_HandsOutACopy(t *testing.T) {
	u := clients.NewFixedUniverse([]string{"SPY", "QQQ"})

	syms, err := u.Constituents(context.Background(), "SPY", time.Now())
	if err != nil {
		t.Fatalf("Constituents: %v", err)
	}
	syms[0] = "AAPL"

	again, err := u.Constituents(context.Background(), "SPY", time.Now())
	if err != nil {
		t.Fatalf("Constituents: %v", err)
	}
	if again[0] != "SPY" {
		t.Fatalf("the universe was changed by the caller: %v", again)
	}
}

func TestFixedUniverse_EmptyListIsNotFound(t *testing.T) {
	u := clients.NewFixedUniverse(nil)

	_, err := u.Constituents(context.Background(), "SPY", time.Now())
	if !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("err = %v, want job.ErrNotFound", err)
	}
}
