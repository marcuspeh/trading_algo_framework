// Package tracker adapts the framework's fills and order intents to the
// trade tracker API through its Go SDK.
//
// The adapter is a FillSink and an OrderSink: order intents are recorded
// when an order is submitted, and fills are translated into tracker
// entries and exits. Delivery is asynchronous through the SDK, so a
// tracker failure never blocks or fails trading. An adapter with an
// empty BaseURL (and no injected client) is a disabled no-op.
package tracker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	sdk "github.com/marcuspeh/trade_recorder/sdk/go"
	"github.com/marcuspeh/trading-framework/order"
)

const (
	// DefaultIntentTTL is how long an order intent is remembered when it
	// has had no fill.
	DefaultIntentTTL = 10 * time.Minute

	defaultCloseTimeout = 5 * time.Second
	qtyEpsilon          = 1e-9
)

// ErrUnknownOrderRef is returned by UpdateLevels when no created entry
// id is known for the order reference.
var ErrUnknownOrderRef = errors.New("tracker: unknown order ref")

// ErrNotStarted is returned by UpdateLevels before Start has completed.
var ErrNotStarted = errors.New("tracker: adapter not started")

// Logger records what the adapter does. It is satisfied by job.Logger.
type Logger interface {
	Info(msg string, fields ...any)
	Warn(msg string, fields ...any)
	Error(msg string, fields ...any)
}

// Client is the subset of *sdk.Client the adapter uses. It is injectable
// so tests can supply a fake or a preconfigured SDK client.
type Client interface {
	Enabled() bool
	UpsertTracker(key string, req sdk.TrackerUpsertRequest, onDone func(sdk.Tracker, error))
	CreateEntry(trackerID string, req sdk.EntryRequest, onDone func(sdk.EntryResponse, error))
	CreateExit(trackerID string, req sdk.ExitRequest, onDone func(sdk.ExitResponse, error))
	UpdateLevels(entryID string, stopLoss, takeProfit *float64, onDone func(sdk.EntryResponse, error))
	ListOpenEntries(ctx context.Context, trackerID string) ([]sdk.Entry, error)
	Close() error
}

// RunInfo is the run metadata sent by PUT /api/v1/trackers/{key}. The
// App fills it at run start; zero fields fall back to Config.
type RunInfo struct {
	Mode          string
	Name          string
	StrategyName  string
	RunID         string
	BrokerAccount string
	BaseCurrency  string
	StartedAt     time.Time
	EndedAt       *time.Time
	Meta          map[string]any
}

// Config configures an Adapter.
type Config struct {
	// BaseURL is the tracker service root (env TRACKER_URL). Empty
	// disables the adapter unless Client is supplied.
	BaseURL string
	// Key is sent as X-API-Key (env TRACKER_KEY).
	Key string
	// Timeout is the per-HTTP-request timeout (default 5s).
	Timeout time.Duration
	// Actor is sent as X-Actor (default "framework").
	Actor string

	// Client overrides the SDK client. It is for tests or a custom
	// transport; when set, BaseURL/Key/Timeout/Actor are not used to
	// build one.
	Client Client
	// Logger receives adapter warnings and status lines.
	Logger Logger

	// TrackerKey is the stable key used in PUT /api/v1/trackers/{key}.
	// When empty, Start derives one from the run metadata:
	//   live:      live:<broker-account>:<strategy> (or live:<strategy>
	//              when the broker account is unavailable; the App logs a
	//              warning when it cannot read the account)
	//   backtest:  backtest:run-<run-id>
	// Backtest runs get a unique generated RunID by default (one tracker
	// per run). Set RunID or TrackerKey explicitly to replay a backtest
	// against the same tracker key.
	TrackerKey string

	// Run metadata defaults. WithRunInfo overrides them before Start.
	Mode         string
	Name         string
	StrategyName string
	// RunID identifies the run. When empty, Start generates one from the
	// clock so each backtest run gets its own tracker key; set it (or
	// TrackerKey) explicitly for deterministic replay against the same
	// tracker.
	RunID         string
	BrokerAccount string
	BaseCurrency  string
	StartedAt     time.Time
	EndedAt       *time.Time
	Meta          map[string]any

	// IntentTTL is how long an order intent is remembered without a
	// fill (default 10m).
	IntentTTL time.Duration
	// Now is the clock used for intent expiry (default time.Now).
	Now func() time.Time
}

// intent is what the adapter remembers about a submitted order.
type intent struct {
	Symbol     string
	Side       order.Side
	Quantity   float64
	StopLoss   *float64
	TakeProfit *float64
	Bracket    bool
	ExpiresAt  time.Time

	// EnteredQty and ExitedQty track how much of a bracket order has
	// filled on the entry side and on the protective exit side. A filled
	// bracket intent lives until ExitedQty covers EnteredQty.
	EnteredQty float64
	ExitedQty  float64
}

type pendingAction struct {
	entry *sdk.EntryRequest
	exit  *sdk.ExitRequest
}

// Adapter translates framework order/fill events into tracker API calls.
// It implements order.FillSink and order.OrderSink.
type Adapter struct {
	client   Client
	disabled bool
	logger   Logger
	ttl      time.Duration
	now      func() time.Time

	mu        sync.Mutex
	cfg       Config
	closed    bool
	ready     bool
	trackerID string
	mode      string
	intents   map[string]intent
	positions map[string]float64
	// entryIDs maps an order_ref to every entry lot id recorded for it
	// (partial entry fills create multiple lots sharing the order_ref).
	entryIDs map[string][]string
}

var (
	_ order.FillSink  = (*Adapter)(nil)
	_ order.OrderSink = (*Adapter)(nil)
)

// New builds an Adapter from cfg. An empty BaseURL without a Client
// yields a disabled no-op adapter: no SDK worker is started and no
// network calls are made.
func New(cfg Config) *Adapter {
	logger := cfg.Logger
	if logger == nil {
		logger = nopLogger{}
	}
	ttl := cfg.IntentTTL
	if ttl <= 0 {
		ttl = DefaultIntentTTL
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	a := &Adapter{
		logger:    logger,
		ttl:       ttl,
		now:       now,
		intents:   map[string]intent{},
		positions: map[string]float64{},
		entryIDs:  map[string][]string{},
	}
	// Keep only the metadata portion of the config; the connection
	// fields are consumed here.
	a.cfg = Config{
		TrackerKey:    strings.TrimSpace(cfg.TrackerKey),
		Mode:          cfg.Mode,
		Name:          cfg.Name,
		StrategyName:  cfg.StrategyName,
		RunID:         cfg.RunID,
		BrokerAccount: cfg.BrokerAccount,
		BaseCurrency:  cfg.BaseCurrency,
		StartedAt:     cfg.StartedAt,
		EndedAt:       cloneTimePtr(cfg.EndedAt),
		Meta:          cloneMeta(cfg.Meta),
	}

	switch {
	case cfg.Client != nil:
		if !cfg.Client.Enabled() {
			a.disabled = true
			return a
		}
		a.client = cfg.Client
	case strings.TrimSpace(cfg.BaseURL) != "":
		a.client = sdk.NewClient(sdk.Config{
			BaseURL: cfg.BaseURL,
			Key:     cfg.Key,
			Timeout: cfg.Timeout,
			Actor:   cfg.Actor,
		})
	default:
		a.disabled = true
	}
	return a
}

// NewFromEnv builds an adapter from TRACKER_URL, TRACKER_KEY and
// TRACKER_TIMEOUT. An empty TRACKER_URL yields a disabled no-op
// adapter.
func NewFromEnv() *Adapter {
	return New(Config{Client: sdk.NewClientFromEnv()})
}

// Enabled reports whether the adapter is active (not disabled or
// closed). A disabled adapter's OnFill/OnOrder are no-ops.
func (a *Adapter) Enabled() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.disabled && !a.closed
}

// WithRunInfo overrides run metadata on the adapter. Non-zero fields
// replace the matching Config defaults; Meta is merged. It is intended
// to be called before Start and returns the adapter for chaining.
func (a *Adapter) WithRunInfo(info RunInfo) *Adapter {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if info.Mode != "" {
		a.cfg.Mode = info.Mode
	}
	if info.Name != "" {
		a.cfg.Name = info.Name
	}
	if info.StrategyName != "" {
		a.cfg.StrategyName = info.StrategyName
	}
	if info.RunID != "" {
		a.cfg.RunID = info.RunID
	}
	if info.BrokerAccount != "" {
		a.cfg.BrokerAccount = info.BrokerAccount
	}
	if info.BaseCurrency != "" {
		a.cfg.BaseCurrency = info.BaseCurrency
	}
	if !info.StartedAt.IsZero() {
		a.cfg.StartedAt = info.StartedAt
	}
	if info.EndedAt != nil {
		a.cfg.EndedAt = cloneTimePtr(info.EndedAt)
	}
	if info.Meta != nil {
		merged := make(map[string]any, len(a.cfg.Meta)+len(info.Meta))
		for k, v := range a.cfg.Meta {
			merged[k] = v
		}
		for k, v := range info.Meta {
			merged[k] = v
		}
		a.cfg.Meta = merged
	}
	return a
}

// Start upserts the tracker metadata and seeds open positions from the
// tracker's open entries. It blocks until the upsert response (and with
// it the tracker id) is received, then seeds synchronously. A disabled
// adapter returns nil without any call.
//
// A seed failure is logged and the adapter still becomes ready with no
// seeded positions: the tracker id is known, so fills can still be
// recorded. If the upsert fails or ctx ends before the response, Start
// returns an error and the adapter stays not ready (fills are dropped
// with a warning).
func (a *Adapter) Start(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.disabled || a.closed {
		a.mu.Unlock()
		return nil
	}
	if a.ready {
		a.mu.Unlock()
		return nil
	}
	cfg := a.cfg
	a.mu.Unlock()

	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "live"
	}
	if mode != "live" && mode != "backtest" {
		return fmt.Errorf("tracker: mode %q must be live or backtest", cfg.Mode)
	}
	now := a.now()
	startedAt := cfg.StartedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	runID := strings.TrimSpace(cfg.RunID)
	if runID == "" {
		runID = now.UTC().Format("20060102T150405.000000000Z")
	}
	strategy := strings.TrimSpace(cfg.StrategyName)
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = strategy
	}
	if name == "" {
		name = mode
	}
	key := strings.TrimSpace(cfg.TrackerKey)
	if key == "" {
		s := strategy
		if s == "" {
			s = "default"
		}
		switch {
		case mode == "backtest":
			key = "backtest:run-" + runID
		case strings.TrimSpace(cfg.BrokerAccount) != "":
			key = "live:" + strings.TrimSpace(cfg.BrokerAccount) + ":" + s
		default:
			key = "live:" + s
		}
	}

	var meta any
	if len(cfg.Meta) > 0 {
		meta = cloneMeta(cfg.Meta)
	}
	req := sdk.TrackerUpsertRequest{
		Mode:          mode,
		Name:          name,
		StrategyName:  optString(strategy),
		RunID:         optString(runID),
		BrokerAccount: optString(strings.TrimSpace(cfg.BrokerAccount)),
		BaseCurrency:  strings.TrimSpace(cfg.BaseCurrency),
		StartedAt:     startedAt,
		EndedAt:       cloneTimePtr(cfg.EndedAt),
		Meta:          meta,
	}

	type upsertResult struct {
		tracker sdk.Tracker
		err     error
	}
	ch := make(chan upsertResult, 1)
	a.client.UpsertTracker(key, req, func(tr sdk.Tracker, err error) {
		ch <- upsertResult{tracker: tr, err: err}
	})

	var trackerID string
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return fmt.Errorf("tracker: upsert %q: %w", key, res.err)
		}
		if res.tracker.ID == "" {
			return fmt.Errorf("tracker: upsert %q: response has no id", key)
		}
		trackerID = res.tracker.ID
	}

	entries, err := a.client.ListOpenEntries(ctx, trackerID)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.logger.Warn("tracker: seed open entries failed",
			"tracker_id", trackerID, "err", err.Error())
	}
	positions := map[string]float64{}
	seededIDs := map[string][]string{}
	for _, e := range entries {
		if e.OrderRef != "" && e.ID != "" {
			seededIDs[e.OrderRef] = appendUnique(seededIDs[e.OrderRef], e.ID)
		}
		rem := e.RemainingQuantity
		if rem <= 0 {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(e.Side)) {
		case "LONG":
			positions[symbolKey(e.Symbol)] += rem
		case "SHORT":
			positions[symbolKey(e.Symbol)] -= rem
		}
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return errors.New("tracker: closed while starting")
	}
	a.trackerID = trackerID
	a.mode = mode
	a.positions = positions
	for ref, ids := range seededIDs {
		for _, id := range ids {
			a.addEntryIDLocked(ref, id)
		}
	}
	a.ready = true
	a.mu.Unlock()

	a.logger.Info("tracker ready",
		"tracker_key", key,
		"tracker_id", trackerID,
		"mode", mode,
		"open_symbols", len(positions),
	)
	return nil
}

// OnOrder remembers the order's intent keyed by its ID (the fill's
// order_ref). Bracket intents drive fill classification; plain intents
// are remembered for observability and expire on the TTL.
func (a *Adapter) OnOrder(o order.Order) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disabled || a.closed {
		return
	}
	now := a.now()
	a.pruneIntentsLocked(now)
	if o.ID == "" {
		return
	}
	a.intents[o.ID] = intent{
		Symbol:     o.Symbol,
		Side:       o.Side,
		Quantity:   o.Quantity,
		StopLoss:   clonePtr(o.StopLoss),
		TakeProfit: clonePtr(o.TakeProfit),
		Bracket:    o.IsBracket(),
		ExpiresAt:  now.Add(a.ttl),
	}
}

// OnFill classifies a fill and enqueues the matching tracker call(s).
//
// Bracket intents (an intent for the fill's order_ref with Bracket true)
// are unambiguous: a fill on the intent's side is an entry carrying the
// intent's SL/TP; a fill on the opposite side is an exit leg, sent with
// order_ref and no reason so the tracker infers it. A bracket intent is
// kept across partial entry and partial exit fills and persists past
// its TTL once filled (its protective legs can rest for days). It is
// evicted only when the cumulative exit fills cover the cumulative
// entry fills. An unfilled bracket intent (or a plain order intent)
// expires on the TTL.
//
// A fill with no live bracket intent is classified against the tracked
// net open position per symbol (seeded from ListOpenEntries and updated
// by every fill): flat or same-side adds are entries; an opposite-side
// fill is an exit with reason MANUAL and symbol only (no order_ref, so
// the tracker matches FIFO by symbol). A close-and-reverse is split
// into an exit for the open quantity and an entry for the remainder.
func (a *Adapter) OnFill(f order.Fill) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.disabled || a.closed {
		a.mu.Unlock()
		return
	}
	if !a.ready || a.trackerID == "" {
		a.mu.Unlock()
		a.logger.Warn("tracker: fill before start; dropping",
			"symbol", f.Symbol,
			"order_ref", f.OrderRef,
			"external_id", f.ExternalID,
		)
		return
	}
	now := a.now()
	a.pruneIntentsLocked(now)
	actions := a.classifyLocked(f, now)
	trackerID := a.trackerID
	a.mu.Unlock()
	a.dispatch(trackerID, actions)
}

// classifyLocked turns a fill into tracker requests and updates the
// tracked intents/positions. The caller holds a.mu.
func (a *Adapter) classifyLocked(f order.Fill, now time.Time) []pendingAction {
	mode := a.mode
	symKey := symbolKey(f.Symbol)
	signed := f.Quantity
	if f.Side == order.Sell {
		signed = -f.Quantity
	}

	if in, ok := a.intents[f.OrderRef]; ok && in.Bracket && f.OrderRef != "" {
		sym := f.Symbol
		if sym == "" {
			sym = in.Symbol
		}
		if f.Side == in.Side {
			req := &sdk.EntryRequest{
				Symbol:     sym,
				Side:       sideName(f.Side),
				Quantity:   f.Quantity,
				Price:      f.Price,
				ExecutedAt: f.Time,
				Commission: f.Commission,
				StopLoss:   clonePtr(in.StopLoss),
				TakeProfit: clonePtr(in.TakeProfit),
				OrderRef:   f.OrderRef,
				ExternalID: f.ExternalID,
				Source:     mode,
			}
			a.positions[symbolKey(sym)] += signed
			// Keep the intent across partial entry fills; once filled it
			// persists until the exit leg(s) close it.
			in.EnteredQty = normalizeQty(in.EnteredQty + f.Quantity)
			in.ExpiresAt = now.Add(a.ttl)
			a.intents[f.OrderRef] = in
			return []pendingAction{{entry: req}}
		}
		// Opposite side of a bracket intent: a protective exit leg.
		// Reason is omitted so the tracker infers it from the levels.
		req := &sdk.ExitRequest{
			Quantity:   f.Quantity,
			Price:      f.Price,
			ExecutedAt: f.Time,
			Commission: f.Commission,
			ExternalID: f.ExternalID,
			OrderRef:   f.OrderRef,
			Symbol:     sym,
			Source:     mode,
		}
		a.positions[symbolKey(sym)] += signed
		in.ExitedQty = normalizeQty(in.ExitedQty + f.Quantity)
		if in.EnteredQty <= qtyEpsilon || in.ExitedQty+qtyEpsilon >= in.EnteredQty {
			// The bracket position is fully closed: evict the intent.
			delete(a.intents, f.OrderRef)
		} else {
			// Partial exit: keep the bracket intent for the rest of the
			// leg so later exit fills stay in order_ref mode.
			in.ExpiresAt = now.Add(a.ttl)
			a.intents[f.OrderRef] = in
		}
		return []pendingAction{{exit: req}}
	}

	// Plain fill: classify against the tracked net position.
	pos := a.positions[symKey]
	sameSide := (pos > 0 && signed > 0) || (pos < 0 && signed < 0)
	if pos == 0 || sameSide {
		req := &sdk.EntryRequest{
			Symbol:     f.Symbol,
			Side:       sideName(f.Side),
			Quantity:   f.Quantity,
			Price:      f.Price,
			ExecutedAt: f.Time,
			Commission: f.Commission,
			OrderRef:   f.OrderRef,
			ExternalID: f.ExternalID,
			Source:     mode,
		}
		a.positions[symKey] = normalizeQty(pos + signed)
		return []pendingAction{{entry: req}}
	}

	openQty := math.Abs(pos)
	closeQty := math.Min(f.Quantity, openQty)
	remaining := f.Quantity - closeQty
	exitCommission := f.Commission
	entryCommission := 0.0
	if remaining > qtyEpsilon && f.Quantity > 0 {
		exitCommission = (f.Commission * closeQty) / f.Quantity
		entryCommission = f.Commission - exitCommission
	}

	actions := []pendingAction{{exit: &sdk.ExitRequest{
		Quantity:   closeQty,
		Price:      f.Price,
		ExecutedAt: f.Time,
		Commission: exitCommission,
		ExternalID: f.ExternalID,
		Symbol:     f.Symbol,
		Reason:     "MANUAL",
		Source:     mode,
	}}}
	if remaining > qtyEpsilon {
		// Close-and-reverse: exit the open quantity, then open the
		// remainder on the fill's side.
		actions = append(actions, pendingAction{entry: &sdk.EntryRequest{
			Symbol:     f.Symbol,
			Side:       sideName(f.Side),
			Quantity:   remaining,
			Price:      f.Price,
			ExecutedAt: f.Time,
			Commission: entryCommission,
			OrderRef:   f.OrderRef,
			ExternalID: f.ExternalID,
			Source:     mode,
		}})
	}
	a.positions[symKey] = normalizeQty(pos + signed)
	return actions
}

// dispatch submits the classified requests to the SDK. Entries record
// their server id under the request's order_ref for later UpdateLevels.
func (a *Adapter) dispatch(trackerID string, actions []pendingAction) {
	for _, act := range actions {
		if act.exit != nil {
			req := *act.exit
			a.client.CreateExit(trackerID, req, func(_ sdk.ExitResponse, err error) {
				if err != nil {
					a.logger.Warn("tracker: create exit failed",
						"order_ref", req.OrderRef,
						"symbol", req.Symbol,
						"external_id", req.ExternalID,
						"err", err.Error(),
					)
				}
			})
		}
		if act.entry != nil {
			req := *act.entry
			a.client.CreateEntry(trackerID, req, func(resp sdk.EntryResponse, err error) {
				if err != nil {
					a.logger.Warn("tracker: create entry failed",
						"order_ref", req.OrderRef,
						"symbol", req.Symbol,
						"external_id", req.ExternalID,
						"err", err.Error(),
					)
					return
				}
				if req.OrderRef == "" || resp.ID == "" {
					return
				}
				a.mu.Lock()
				if !a.closed && !a.disabled {
					a.addEntryIDLocked(req.OrderRef, resp.ID)
				}
				a.mu.Unlock()
			})
		}
	}
}

// EntryID returns the first (oldest) tracker entry id captured or seeded
// for an order reference. Partial fills create multiple entry lots
// under one order_ref; use EntryIDs for all of them.
func (a *Adapter) EntryID(orderRef string) (string, bool) {
	if a == nil {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := a.entryIDs[orderRef]
	if len(ids) == 0 {
		return "", false
	}
	return ids[0], true
}

// EntryIDs returns every tracker entry id captured or seeded for an
// order reference, in creation/seed order.
func (a *Adapter) EntryIDs(orderRef string) []string {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := a.entryIDs[orderRef]
	if len(ids) == 0 {
		return nil
	}
	return append([]string(nil), ids...)
}

// UpdateLevels updates the current stop-loss and take-profit of every
// entry lot recorded (or seeded) for orderRef. Partial entry fills
// share one order_ref, so all their entry ids are updated. A nil level
// clears it. It returns ErrUnknownOrderRef when no entry id is known
// (the CreateEntry response has not arrived yet, or the order_ref is
// unknown).
func (a *Adapter) UpdateLevels(orderRef string, stopLoss, takeProfit *float64) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	if a.disabled || a.closed {
		a.mu.Unlock()
		return nil
	}
	if !a.ready || a.trackerID == "" {
		a.mu.Unlock()
		return ErrNotStarted
	}
	entryIDs := append([]string(nil), a.entryIDs[orderRef]...)
	a.mu.Unlock()
	if len(entryIDs) == 0 {
		return fmt.Errorf("%w: %q", ErrUnknownOrderRef, orderRef)
	}
	sl, tp := clonePtr(stopLoss), clonePtr(takeProfit)
	for _, entryID := range entryIDs {
		entryID := entryID
		a.client.UpdateLevels(entryID, clonePtr(sl), clonePtr(tp), func(_ sdk.EntryResponse, err error) {
			if err != nil {
				a.logger.Warn("tracker: update levels failed",
					"entry_id", entryID,
					"order_ref", orderRef,
					"err", err.Error(),
				)
			}
		})
	}
	return nil
}

// addEntryIDLocked records an entry id for orderRef, ignoring duplicates.
// The caller holds a.mu.
func (a *Adapter) addEntryIDLocked(orderRef, id string) {
	a.entryIDs[orderRef] = appendUnique(a.entryIDs[orderRef], id)
}

func appendUnique(ids []string, id string) []string {
	for _, existing := range ids {
		if existing == id {
			return ids
		}
	}
	return append(ids, id)
}

// Shutdown stops accepting events and drains the adapter's queued SDK
// work. It is a no-op on a disabled adapter.
func (a *Adapter) Shutdown(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	if a.disabled || a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return nil
	}
	if s, ok := client.(interface{ Shutdown(context.Context) error }); ok {
		return s.Shutdown(ctx)
	}
	return client.Close()
}

// Close calls Shutdown with a 5 second timeout.
func (a *Adapter) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
	defer cancel()
	return a.Shutdown(ctx)
}

// pruneIntentsLocked evicts unfilled intents whose TTL has elapsed. A
// bracket intent that has received an entry fill is never expired by
// the TTL: its protective exit legs can rest for days, and the intent
// is evicted when the exit fills close the entered quantity.
func (a *Adapter) pruneIntentsLocked(now time.Time) {
	for ref, in := range a.intents {
		if in.Bracket && in.EnteredQty > qtyEpsilon {
			continue
		}
		if !now.Before(in.ExpiresAt) {
			delete(a.intents, ref)
		}
	}
}

func sideName(s order.Side) string {
	if s == order.Sell {
		return "SHORT"
	}
	return "LONG"
}

func symbolKey(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

func normalizeQty(q float64) float64 {
	if math.Abs(q) <= qtyEpsilon {
		return 0
	}
	return q
}

func clonePtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneMeta(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

type nopLogger struct{}

func (nopLogger) Info(string, ...any)  {}
func (nopLogger) Warn(string, ...any)  {}
func (nopLogger) Error(string, ...any) {}
