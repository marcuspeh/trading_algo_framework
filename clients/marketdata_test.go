package clients_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	marketdata "github.com/marcuspeh/market-data-service/sdk/go"
	"github.com/marcuspeh/trading-framework/clients"
	"github.com/marcuspeh/trading-framework/job"
)

// fakeMDS mimics the market-data-service /constituents contract:
//   - `etf` and `date` query params are both required
//   - a date with no snapshot yields 404 "No constituents snapshot for ..."
//   - an unsupported symbol yields 400
//   - constituents come back as a flat []string
type fakeMDS struct {
	snapshots map[string]map[string][]string // etf -> date -> tickers
	supported map[string]bool
	requests  []string
}

func (f *fakeMDS) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/constituents", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		etf := q.Get("etf")
		if q.Get("date") != "" {
			f.requests = append(f.requests, etf+"@"+q.Get("date"))
			if etf == "" {
				http.Error(w, `{"detail":[{"msg":"Field required"}]}`, http.StatusUnprocessableEntity)
				return
			}
			if !f.supported[etf] {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"detail": "Symbol '" + etf + "' is not supported.",
				})
				return
			}
			tickers, ok := f.snapshots[etf][q.Get("date")]
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]string{
					"detail": "'No constituents snapshot for " + etf + " on " + q.Get("date") + "'",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"symbol": etf, "date": q.Get("date"),
				"constituents": tickers, "source": "parquet",
			})
			return
		}

		fromS, toS := q.Get("from"), q.Get("to")
		f.requests = append(f.requests, etf+"@"+fromS+".."+toS)
		if etf == "" || fromS == "" || toS == "" {
			http.Error(w, `{"detail":[{"msg":"Field required"}]}`, http.StatusUnprocessableEntity)
			return
		}
		if !f.supported[etf] {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"detail": "Symbol '" + etf + "' is not supported.",
			})
			return
		}
		from, err1 := time.Parse("2006-01-02", fromS)
		to, err2 := time.Parse("2006-01-02", toS)
		if err1 != nil || err2 != nil || to.Before(from) {
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		var dates []string
		for d := range f.snapshots[etf] {
			pd, err := time.Parse("2006-01-02", d)
			if err != nil {
				continue
			}
			if !pd.Before(from) && !pd.After(to) {
				dates = append(dates, d)
			}
		}
		sort.Strings(dates)
		if len(dates) == 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"detail": "No constituents snapshot for " + etf + " between " + fromS + " and " + toS,
			})
			return
		}
		snaps := make([]map[string]any, 0, len(dates))
		for _, d := range dates {
			snaps = append(snaps, map[string]any{
				"date": d, "constituents": f.snapshots[etf][d],
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"symbol": etf, "from": fromS, "to": toS,
			"snapshots": snaps, "source": "parquet",
		})
	})
	return mux
}

// writeJSON writes a JSON body, matching the service's error shape.
func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func newFakeMDS(t *testing.T, snapshots map[string]map[string][]string, supported ...string) (*fakeMDS, *httptest.Server) {
	t.Helper()
	sup := map[string]bool{}
	for _, s := range supported {
		sup[s] = true
	}
	f := &fakeMDS{snapshots: snapshots, supported: sup}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, srv
}

func TestConstituents_SDKReturnsTickers(t *testing.T) {
	_, srv := newFakeMDS(t, map[string]map[string][]string{
		"SPY": {"2024-01-08": {"NVDA", "AAPL", "MSFT"}},
	}, "SPY")

	u := clients.NewConstituents(marketdata.NewClient(srv.URL))
	got, err := u.Constituents(context.Background(), "SPY", time.Date(2024, 1, 8, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	want := []string{"NVDA", "AAPL", "MSFT"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

// The service stores one snapshot per calendar day, so a date without
// one must resolve to the most recent earlier snapshot.
func TestConstituents_FallsBackToMostRecentSnapshot(t *testing.T) {
	f, srv := newFakeMDS(t, map[string]map[string][]string{
		"SPY": {"2024-01-05": {"OLD"}},
	}, "SPY")

	u := clients.NewConstituents(marketdata.NewClient(srv.URL))
	got, err := u.Constituents(context.Background(), "SPY", time.Date(2024, 1, 8, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(got) != 1 || got[0] != "OLD" {
		t.Fatalf("got %v want [OLD]", got)
	}
	t.Logf("requests: %v", f.requests)
}

// An unsupported symbol is a hard error, not something to walk back on.
func TestConstituents_UnsupportedSymbolFailsFast(t *testing.T) {
	f, srv := newFakeMDS(t, map[string]map[string][]string{
		"SPY": {"2024-01-08": {"AAPL"}},
	}, "SPY")

	u := clients.NewConstituents(marketdata.NewClient(srv.URL))
	_, err := u.Constituents(context.Background(), "NOPE", time.Date(2024, 1, 8, 0, 0, 0, 0, time.UTC))
	if err == nil {
		t.Fatal("expected error for unsupported symbol")
	}
	t.Logf("err=%v", err)
	if len(f.requests) != 1 {
		t.Fatalf("expected 1 request, got %d: %v", len(f.requests), f.requests)
	}
}

func TestConstituents_NoSnapshotAnywhereReturnsNotFound(t *testing.T) {
	_, srv := newFakeMDS(t, map[string]map[string][]string{}, "SPY")

	u := clients.NewConstituents(marketdata.NewClient(srv.URL))
	_, err := u.Constituents(context.Background(), "SPY", time.Date(2024, 1, 8, 0, 0, 0, 0, time.UTC))
	if !errors.Is(err, job.ErrNotFound) {
		t.Fatalf("err=%v want ErrNotFound", err)
	}
}

func TestConstituents_ValidatesInput(t *testing.T) {
	u := clients.NewConstituents(marketdata.NewClient("http://localhost:1"))
	if _, err := u.Constituents(context.Background(), "", time.Now()); err == nil {
		t.Fatal("expected error for empty symbol")
	}
	nilClient := clients.NewConstituents(nil)
	if _, err := nilClient.Constituents(context.Background(), "SPY", time.Now()); err == nil {
		t.Fatal("expected error for nil client")
	}
}

// The adapter must speak the SDK's contract, so a raw SDK client works
// with no wrapper.
func TestConstituents_AcceptsRawSDKClient(t *testing.T) {
	var c clients.Universe = marketdata.NewClient("http://localhost:1")
	if c == nil {
		t.Fatal("unreachable")
	}
}

// With a horizon the adapter asks the service for a range of snapshot
// dates once per chunk, and answers later sessions from that cache.
func TestConstituents_HorizonPrefetchesInChunksAndCaches(t *testing.T) {
	f, srv := newFakeMDS(t, map[string]map[string][]string{
		"SPY": {
			"2024-01-05": {"OLD"},
			"2024-01-08": {"JAN"},
			"2024-02-01": {"FEB"},
			"2025-01-02": {"NEXT"},
		},
	}, "SPY")

	u := clients.NewConstituents(marketdata.NewClient(srv.URL)).
		WithHorizon(time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC))

	day := func(s string) time.Time {
		t.Helper()
		d, err := time.Parse("2006-01-02", s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	expect := func(date, want string) {
		t.Helper()
		got, err := u.Constituents(context.Background(), "SPY", day(date))
		if err != nil {
			t.Fatalf("%s: err=%v", date, err)
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: got %v want [%s]", date, got, want)
		}
	}

	expect("2024-01-08", "JAN")
	if len(f.requests) != 1 {
		t.Fatalf("after first read: requests=%v, want 1", f.requests)
	}
	if f.requests[0] != "SPY@2024-01-01..2024-03-17" {
		t.Fatalf("range request = %q", f.requests[0])
	}

	// The rest of the chunk is served from the cache, including dates
	// with no snapshot of their own, which resolve to the latest one.
	expect("2024-01-09", "JAN")
	expect("2024-02-02", "FEB")
	if len(f.requests) != 1 {
		t.Fatalf("within chunk: requests=%v, want still 1", f.requests)
	}

	// A date in the next chunk asks the service once more.
	expect("2025-01-02", "NEXT")
	if len(f.requests) != 2 {
		t.Fatalf("next chunk: requests=%v, want 2", f.requests)
	}
	if f.requests[1] != "SPY@2024-12-26..2025-02-01" {
		t.Fatalf("second range request = %q", f.requests[1])
	}
}

// A range the service has no snapshots for is not asked for again on
// every session of that range.
func TestConstituents_HorizonCachesAnEmptyRange(t *testing.T) {
	f, srv := newFakeMDS(t, map[string]map[string][]string{}, "SPY")

	u := clients.NewConstituents(marketdata.NewClient(srv.URL)).
		WithHorizon(time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC))

	for _, d := range []string{"2024-01-10", "2024-01-10", "2024-01-11"} {
		day, _ := time.Parse("2006-01-02", d)
		if _, err := u.Constituents(context.Background(), "SPY", day); !errors.Is(err, job.ErrNotFound) {
			t.Fatalf("%s: err=%v want ErrNotFound", d, err)
		}
	}
	if len(f.requests) != 1 {
		t.Fatalf("requests=%v, want 1 range request", f.requests)
	}
}
