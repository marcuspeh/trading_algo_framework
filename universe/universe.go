// Package universe defines the interface the framework uses to fetch
// ETF/index constituents. The clients/ package supplies the real adapter.
package universe

import (
	"context"
	"time"
)

type Client interface {
	Constituents(ctx context.Context, etf string, asOf time.Time) ([]string, error)
}

// Prefetcher is a universe client that can be told how far ahead to
// prefetch its snapshots.
//
// A backtest reads a fixed window, so a client that can prefetch fills
// its cache a chunk at a time and asks the service once per chunk
// rather than once per session. The App sets the horizon when it builds
// the backtest stack.
type Prefetcher interface {
	// SetHorizon sets the last date the client needs snapshots for.
	SetHorizon(end time.Time)
}
