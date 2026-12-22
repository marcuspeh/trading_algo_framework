module github.com/marcuspeh/trading-framework

go 1.24

require (
	github.com/marcuspeh/go-tools v0.0.0-20260322035212-e79095b18af5
	github.com/marcuspeh/ibkr-proxy/sdk/go v0.0.0-20260904165025-4b70f50df904
	github.com/marcuspeh/indicators-go v0.0.0-20260830162248-a9470b0a6c0a
	github.com/marcuspeh/market-data-service/sdk/go v0.0.0-20261216173219-b92393fdee9a
	github.com/marcuspeh/trade_recorder/sdk/go v0.0.0
	modernc.org/sqlite v1.34.5
)

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/go-resty/resty/v2 v2.16.5 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/net v0.33.0 // indirect
	golang.org/x/sync v0.11.0 // indirect
	golang.org/x/sys v0.28.0 // indirect
	modernc.org/libc v1.55.3 // indirect
	modernc.org/mathutil v1.6.0 // indirect
	modernc.org/memory v1.8.0 // indirect
)

// TEMPORARY: the trade_recorder SDK is developed locally and has not been
// pushed to the remote yet (the proxy's @main snapshot predates sdk/go).
// Replace with the published module version once it is pushed.
replace github.com/marcuspeh/trade_recorder/sdk/go => ../trade_recorder/sdk/go
