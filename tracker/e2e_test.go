package tracker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/marcuspeh/trade_recorder/sdk/go"
	"github.com/marcuspeh/trading-framework/broker"
	"github.com/marcuspeh/trading-framework/broker/mock"
	"github.com/marcuspeh/trading-framework/calendar"
	"github.com/marcuspeh/trading-framework/calendar/published"
	"github.com/marcuspeh/trading-framework/clock"
	"github.com/marcuspeh/trading-framework/execution"
	"github.com/marcuspeh/trading-framework/fills"
	"github.com/marcuspeh/trading-framework/logging"
	"github.com/marcuspeh/trading-framework/order"
	"github.com/marcuspeh/trading-framework/portfolio"
	"github.com/marcuspeh/trading-framework/tracker"
)

const e2eQtyEps = 1e-9

// e2eServer is a small in-memory trade tracker API used by the parity
// test. It implements the endpoints the adapter uses (tracker upsert,
// open-entry seeding, entry/exit create) with the real backend's
// idempotency rules: a duplicate external_id with the same economic
// fingerprint returns the existing record with 200 without appending;
// a duplicate external_id with a mismatched fingerprint returns 409
// idempotency_conflict without appending.
type e2eServer struct {
	srv *httptest.Server

	mu         sync.Mutex
	trackers   map[string]*e2eTracker
	byID       map[string]*e2eTracker
	entries    map[string]*sdk.Entry
	entryOrder []string
	entryByExt map[string]string
	exitsByExt map[string]*e2eStoredExit
	allExits   []sdk.Exit
	requests   []e2eHTTPRecord
	failOnce   map[string]bool

	seqTracker int
	seqEntry   int
	seqExit    int
}

type e2eTracker struct {
	ID         string
	Key        string
	UpsertRaw  map[string]any
	UpsertBody []byte
	Creates    []e2eCapture
}

type e2eCapture struct {
	Kind   string
	Fields map[string]any
	Body   []byte
}

type e2eStoredExit struct {
	Allocations []sdk.Exit
}

type e2eHTTPRecord struct {
	Method   string
	Path     string
	RawQuery string
	Body     []byte
	Status   int
	Actor    string
	APIKey   string
}

type e2eStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *e2eStatusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func newE2EServer(t *testing.T) *e2eServer {
	t.Helper()
	s := &e2eServer{
		trackers:   map[string]*e2eTracker{},
		byID:       map[string]*e2eTracker{},
		entries:    map[string]*sdk.Entry{},
		entryByExt: map[string]string{},
		exitsByExt: map[string]*e2eStoredExit{},
		failOnce:   map[string]bool{},
	}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

// failOnceOn makes the next create with this kind ("entry" or "exit")
// and external_id record the payload and then answer 500. The retry
// sees the recorded external_id and is answered 200 with the existing
// record.
func (s *e2eServer) failOnceOn(kind, externalID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failOnce[kind+"|"+externalID] = true
}

func (s *e2eServer) consumeFailLocked(kind, externalID string) bool {
	if externalID == "" {
		return false
	}
	key := kind + "|" + externalID
	if !s.failOnce[key] {
		return false
	}
	delete(s.failOnce, key)
	return true
}

func (s *e2eServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	sw := &e2eStatusWriter{ResponseWriter: w, status: http.StatusOK}
	sw.Header().Set("Content-Type", "application/json")
	s.handle(sw, r, body)
	s.mu.Lock()
	s.requests = append(s.requests, e2eHTTPRecord{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Body:     append([]byte(nil), body...),
		Status:   sw.status,
		Actor:    r.Header.Get("X-Actor"),
		APIKey:   r.Header.Get("X-API-Key"),
	})
	s.mu.Unlock()
}

func (s *e2eServer) handle(w http.ResponseWriter, r *http.Request, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	path := r.URL.Path
	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(path, "/api/v1/trackers/"):
		s.handleUpsertLocked(w, strings.TrimPrefix(path, "/api/v1/trackers/"), body)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v1/trackers/") &&
		strings.HasSuffix(path, "/entries"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/trackers/"), "/entries")
		s.handleListEntriesLocked(w, r, id)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/api/v1/trackers/") &&
		strings.HasSuffix(path, "/entries"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/trackers/"), "/entries")
		s.handleCreateEntryLocked(w, id, body)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/api/v1/trackers/") &&
		strings.HasSuffix(path, "/exits"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/trackers/"), "/exits")
		s.handleCreateExitLocked(w, id, body)
	default:
		e2eWriteJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func e2eWriteJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *e2eServer) handleUpsertLocked(w http.ResponseWriter, key string, body []byte) {
	var req sdk.TrackerUpsertRequest
	if err := json.Unmarshal(body, &req); err != nil {
		e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	tr, ok := s.trackers[key]
	if !ok {
		s.seqTracker++
		tr = &e2eTracker{ID: fmt.Sprintf("tracker-%d", s.seqTracker), Key: key}
		s.trackers[key] = tr
		s.byID[tr.ID] = tr
	}
	tr.UpsertRaw = raw
	tr.UpsertBody = append([]byte(nil), body...)
	e2eWriteJSON(w, http.StatusOK, map[string]any{
		"id":   tr.ID,
		"key":  tr.Key,
		"mode": req.Mode,
		"name": req.Name,
	})
}

func (s *e2eServer) handleListEntriesLocked(w http.ResponseWriter, r *http.Request, trackerID string) {
	if s.byID[trackerID] == nil {
		e2eWriteJSON(w, http.StatusNotFound, map[string]any{"error": "tracker not found"})
		return
	}
	statuses := map[string]bool{}
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		for _, st := range strings.Split(raw, ",") {
			statuses[strings.TrimSpace(st)] = true
		}
	}
	entries := []sdk.Entry{}
	for _, id := range s.entryOrder {
		e := s.entries[id]
		if e.TrackerID != trackerID {
			continue
		}
		if len(statuses) > 0 && !statuses[e.Status] {
			continue
		}
		entries = append(entries, *e)
	}
	e2eWriteJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *e2eServer) handleCreateEntryLocked(w http.ResponseWriter, trackerID string, body []byte) {
	tr := s.byID[trackerID]
	if tr == nil {
		e2eWriteJSON(w, http.StatusNotFound, map[string]any{"error": "tracker not found"})
		return
	}
	var in sdk.EntryRequest
	if err := json.Unmarshal(body, &in); err != nil {
		e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	extKey := trackerID + "|" + in.ExternalID
	if in.ExternalID != "" {
		if id, ok := s.entryByExt[extKey]; ok {
			if s.consumeFailLocked("entry", in.ExternalID) {
				e2eWriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "injected failure"})
				return
			}
			if !e2eEntryFingerprintEqual(s.entries[id], in) {
				e2eWriteJSON(w, http.StatusConflict, map[string]any{
					"error": map[string]any{
						"code":    "idempotency_conflict",
						"message": "external_id was already used with a different request",
					},
				})
				return
			}
			e2eWriteJSON(w, http.StatusOK, sdk.EntryResponse{
				Entry:    *s.entries[id],
				Warnings: []string{},
			})
			return
		}
	}

	s.seqEntry++
	id := fmt.Sprintf("entry-%d", s.seqEntry)
	entry := &sdk.Entry{
		ID:                id,
		TrackerID:         trackerID,
		ExternalID:        in.ExternalID,
		OrderRef:          in.OrderRef,
		Symbol:            in.Symbol,
		Side:              in.Side,
		Quantity:          in.Quantity,
		RemainingQuantity: in.Quantity,
		EntryPrice:        in.Price,
		EntryTime:         in.ExecutedAt,
		Commission:        in.Commission,
		InitialSL:         e2eCloneFloat(in.StopLoss),
		InitialTP:         e2eCloneFloat(in.TakeProfit),
		CurrentSL:         e2eCloneFloat(in.StopLoss),
		CurrentTP:         e2eCloneFloat(in.TakeProfit),
		Status:            "OPEN",
		Source:            in.Source,
		Notes:             in.Notes,
		Tags:              in.Tags,
		CreatedAt:         in.ExecutedAt,
		UpdatedAt:         in.ExecutedAt,
	}
	s.entries[id] = entry
	s.entryOrder = append(s.entryOrder, id)
	if in.ExternalID != "" {
		s.entryByExt[extKey] = id
	}
	tr.Creates = append(tr.Creates, e2eCapture{
		Kind:   "entry",
		Fields: raw,
		Body:   append([]byte(nil), body...),
	})

	if s.consumeFailLocked("entry", in.ExternalID) {
		e2eWriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "injected failure"})
		return
	}
	e2eWriteJSON(w, http.StatusCreated, sdk.EntryResponse{
		Entry:    *entry,
		Warnings: []string{},
	})
}

func (s *e2eServer) handleCreateExitLocked(w http.ResponseWriter, trackerID string, body []byte) {
	tr := s.byID[trackerID]
	if tr == nil {
		e2eWriteJSON(w, http.StatusNotFound, map[string]any{"error": "tracker not found"})
		return
	}
	var in sdk.ExitRequest
	if err := json.Unmarshal(body, &in); err != nil {
		e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	extKey := trackerID + "|" + in.ExternalID
	if in.ExternalID != "" {
		if existing, ok := s.exitsByExt[extKey]; ok {
			if s.consumeFailLocked("exit", in.ExternalID) {
				e2eWriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "injected failure"})
				return
			}
			if !e2eExitFingerprintEqual(existing.Allocations, in) {
				e2eWriteJSON(w, http.StatusConflict, map[string]any{
					"error": map[string]any{
						"code":    "idempotency_conflict",
						"message": "external_id was already used with a different request",
					},
				})
				return
			}
			e2eWriteJSON(w, http.StatusOK, sdk.ExitResponse{
				Allocations: existing.Allocations,
				Created:     false,
			})
			return
		}
	}

	candidates := s.exitCandidatesLocked(trackerID, in)
	available := 0.0
	for _, e := range candidates {
		available += e.RemainingQuantity
	}
	if available+e2eQtyEps < in.Quantity {
		e2eWriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":     "over-close",
			"available": available,
			"requested": in.Quantity,
		})
		return
	}

	allocations := []sdk.Exit{}
	remaining := in.Quantity
	for _, e := range candidates {
		if remaining <= e2eQtyEps {
			break
		}
		take := math.Min(remaining, e.RemainingQuantity)
		commission := 0.0
		if in.Quantity > e2eQtyEps {
			commission = in.Commission * take / in.Quantity
		}
		s.seqExit++
		reasonSource := "EXPLICIT"
		if in.Reason == "" {
			// Reason omitted: the real tracker infers it from the entry's
			// levels/history and records the provenance as INFERRED.
			reasonSource = "INFERRED"
		}
		alloc := sdk.Exit{
			ID:           fmt.Sprintf("exit-%d", s.seqExit),
			TrackerID:    trackerID,
			EntryID:      e.ID,
			ExternalID:   in.ExternalID,
			Quantity:     take,
			Price:        in.Price,
			ExitTime:     in.ExecutedAt,
			Commission:   commission,
			Reason:       in.Reason,
			ReasonSource: reasonSource,
			Source:       in.Source,
			Notes:        in.Notes,
			CreatedAt:    in.ExecutedAt,
			UpdatedAt:    in.ExecutedAt,
			RealizedPnL:  0,
		}
		e.RemainingQuantity -= take
		if e.RemainingQuantity < e2eQtyEps {
			e.RemainingQuantity = 0
		}
		e2eRefreshEntryStatus(e)
		e.UpdatedAt = in.ExecutedAt
		allocations = append(allocations, alloc)
		s.allExits = append(s.allExits, alloc)
		remaining -= take
	}
	if in.ExternalID != "" {
		s.exitsByExt[extKey] = &e2eStoredExit{Allocations: allocations}
	}
	tr.Creates = append(tr.Creates, e2eCapture{
		Kind:   "exit",
		Fields: raw,
		Body:   append([]byte(nil), body...),
	})

	if s.consumeFailLocked("exit", in.ExternalID) {
		e2eWriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "injected failure"})
		return
	}
	e2eWriteJSON(w, http.StatusCreated, sdk.ExitResponse{
		Allocations: allocations,
		Created:     true,
	})
}

func (s *e2eServer) exitCandidatesLocked(trackerID string, in sdk.ExitRequest) []*sdk.Entry {
	var out []*sdk.Entry
	for _, id := range s.entryOrder {
		e := s.entries[id]
		if e.TrackerID != trackerID || e.RemainingQuantity <= e2eQtyEps {
			continue
		}
		if in.EntryID != "" && e.ID != in.EntryID {
			continue
		}
		if in.OrderRef != "" && e.OrderRef != in.OrderRef {
			continue
		}
		if in.Symbol != "" && e.Symbol != in.Symbol {
			continue
		}
		if in.OrderRef == "" && in.EntryID == "" && in.Symbol == "" {
			continue
		}
		out = append(out, e)
	}
	return out
}

// e2eEntryFingerprintEqual mirrors the backend's active-entry replay
// fingerprint: symbol, side, quantity, entry price, entry time,
// commission and initial SL/TP. order_ref, notes, tags and source are
// excluded. A mismatch is a 409 idempotency_conflict, not a replay.
func e2eEntryFingerprintEqual(e *sdk.Entry, in sdk.EntryRequest) bool {
	return e.Symbol == in.Symbol &&
		e.Side == in.Side &&
		e2eAmountEqual(e.Quantity, in.Quantity) &&
		e2eAmountEqual(e.EntryPrice, in.Price) &&
		e2eTimeEqual(e.EntryTime, in.ExecutedAt) &&
		e2eAmountEqual(e.Commission, in.Commission) &&
		e2eFloatPtrEqual(e.InitialSL, in.StopLoss) &&
		e2eFloatPtrEqual(e.InitialTP, in.TakeProfit)
}

// e2eExitFingerprintEqual mirrors the backend's exit replay fingerprint:
// each allocation's price and exit time, total quantity and commission,
// and reason classification (explicit reason/source vs inferred).
func e2eExitFingerprintEqual(rows []sdk.Exit, in sdk.ExitRequest) bool {
	if len(rows) == 0 {
		return false
	}
	totalQty := 0.0
	totalCommission := 0.0
	reason := strings.TrimSpace(in.Reason)
	for _, r := range rows {
		if !e2eAmountEqual(r.Price, in.Price) || !e2eTimeEqual(r.ExitTime, in.ExecutedAt) {
			return false
		}
		totalQty += r.Quantity
		totalCommission += r.Commission
		if reason != "" {
			if r.Reason != reason || r.ReasonSource == "INFERRED" {
				return false
			}
		} else if r.ReasonSource != "INFERRED" {
			return false
		}
	}
	return e2eAmountEqual(totalQty, in.Quantity) &&
		e2eAmountEqual(totalCommission, in.Commission)
}

func e2eAmountEqual(a, b float64) bool {
	return math.Abs(e2eRound6(a)-e2eRound6(b)) <= 1e-9
}

func e2eRound6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

func e2eTimeEqual(a, b time.Time) bool {
	return a.UTC().Round(time.Millisecond).Equal(b.UTC().Round(time.Millisecond))
}

func e2eFloatPtrEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return e2eAmountEqual(*a, *b)
}

func e2eRefreshEntryStatus(e *sdk.Entry) {
	switch {
	case e.RemainingQuantity <= e2eQtyEps:
		e.Status = "CLOSED"
	case e.RemainingQuantity+e2eQtyEps < e.Quantity:
		e.Status = "PARTIALLY_CLOSED"
	default:
		e.Status = "OPEN"
	}
}

func e2eCloneFloat(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (s *e2eServer) requestsSnapshot() []e2eHTTPRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]e2eHTTPRecord, 0, len(s.requests))
	for _, r := range s.requests {
		cp := r
		cp.Body = append([]byte(nil), r.Body...)
		out = append(out, cp)
	}
	return out
}

func (s *e2eServer) upsertBody(key string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.trackers[key]
	if tr == nil {
		return nil
	}
	return append([]byte(nil), tr.UpsertBody...)
}

func (s *e2eServer) captures(key string) []e2eCapture {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.trackers[key]
	if tr == nil {
		return nil
	}
	out := make([]e2eCapture, 0, len(tr.Creates))
	for _, c := range tr.Creates {
		out = append(out, e2eCapture{
			Kind: c.Kind,
			Body: append([]byte(nil), c.Body...),
		})
	}
	return out
}

func (s *e2eServer) counts(key string) (entries, exits int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.trackers[key]
	if tr == nil {
		return 0, 0
	}
	for _, id := range s.entryOrder {
		if s.entries[id].TrackerID == tr.ID {
			entries++
		}
	}
	for _, ex := range s.allExits {
		if ex.TrackerID == tr.ID {
			exits++
		}
	}
	return entries, exits
}

func (s *e2eServer) recordCount(externalID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, id := range s.entryOrder {
		if s.entries[id].ExternalID == externalID {
			n++
		}
	}
	for _, ex := range s.allExits {
		if ex.ExternalID == externalID {
			n++
		}
	}
	return n
}

func (s *e2eServer) snapshotJSON() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	type trackerView struct {
		ID     string         `json:"id"`
		Upsert map[string]any `json:"upsert"`
	}
	type captureView struct {
		Kind   string         `json:"kind"`
		Fields map[string]any `json:"fields"`
	}
	type captureSet struct {
		Upsert  map[string]any `json:"upsert"`
		Creates []captureView  `json:"creates"`
	}
	type snapshot struct {
		Trackers map[string]trackerView `json:"trackers"`
		Entries  []sdk.Entry            `json:"entries"`
		Exits    []sdk.Exit             `json:"exits"`
		Captures map[string]captureSet  `json:"captures"`
	}

	snap := snapshot{
		Trackers: map[string]trackerView{},
		Entries:  []sdk.Entry{},
		Exits:    []sdk.Exit{},
		Captures: map[string]captureSet{},
	}
	for key, tr := range s.trackers {
		snap.Trackers[key] = trackerView{ID: tr.ID, Upsert: tr.UpsertRaw}
		cs := captureSet{Upsert: tr.UpsertRaw, Creates: []captureView{}}
		for _, c := range tr.Creates {
			cs.Creates = append(cs.Creates, captureView{Kind: c.Kind, Fields: c.Fields})
		}
		snap.Captures[key] = cs
	}
	for _, id := range s.entryOrder {
		snap.Entries = append(snap.Entries, *s.entries[id])
	}
	snap.Exits = append(snap.Exits, s.allExits...)
	out, err := json.Marshal(snap)
	if err != nil {
		panic(err)
	}
	return out
}

// e2eRecordingSink is the run's other fill sink (the tearsheet's place in
// the fan-out). It proves the tracker adapter does not swallow fills.
type e2eRecordingSink struct {
	mu    sync.Mutex
	fills []order.Fill
}

func (s *e2eRecordingSink) OnFill(f order.Fill) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fills = append(s.fills, f)
}

func (s *e2eRecordingSink) snapshot() []order.Fill {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]order.Fill(nil), s.fills...)
}

// e2eLiveBroker is a fake live broker. It acknowledges orders with
// deterministic ids; fills are delivered separately through the real
// fills webhook handler, as a live broker would.
type e2eLiveBroker struct {
	mu   sync.Mutex
	next int
}

func (b *e2eLiveBroker) id() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.next == 0 {
		b.next = 100
	}
	id := b.next
	b.next++
	return id
}

func (b *e2eLiveBroker) Health(context.Context) (*broker.HealthResponse, error) {
	return &broker.HealthResponse{Status: "ok", IBKRConnected: true}, nil
}

func (b *e2eLiveBroker) PlaceMarketOrder(context.Context, broker.MarketOrderRequest, string) (*broker.OrderResponse, error) {
	id := b.id()
	return &broker.OrderResponse{OrderId: id, PermId: id, Status: "Filled"}, nil
}

func (b *e2eLiveBroker) PlaceLimitOrder(context.Context, broker.LimitOrderRequest, string) (*broker.OrderResponse, error) {
	id := b.id()
	return &broker.OrderResponse{OrderId: id, PermId: id, Status: "Submitted"}, nil
}

func (b *e2eLiveBroker) PlaceBracketOrder(context.Context, broker.BracketOrderRequest, string) (*broker.BracketOrderResponse, error) {
	id := b.id()
	return &broker.BracketOrderResponse{ParentOrderId: id, ParentPermId: id, Status: "Submitted"}, nil
}

func (b *e2eLiveBroker) UpdateOrder(_ context.Context, id int, _ broker.UpdateOrderRequest) (*broker.OrderResponse, error) {
	return &broker.OrderResponse{OrderId: id}, nil
}

func (b *e2eLiveBroker) CancelOrder(context.Context, int) error { return nil }

func (b *e2eLiveBroker) GetPositions(context.Context) ([]broker.PositionResponse, error) {
	return nil, nil
}

func (b *e2eLiveBroker) GetOpenOrders(context.Context) ([]broker.OpenOrderResponse, error) {
	return nil, nil
}

func (b *e2eLiveBroker) GetAccountNAV(context.Context) (*broker.AccountNAVResponse, error) {
	return &broker.AccountNAVResponse{Account: "DU777", NAV: 100_000, Currency: "USD"}, nil
}

// e2eBars serves the daily bars the mock broker fills against.
type e2eBars map[string]order.Bar

func (b e2eBars) Bar(symbol string, date time.Time) (order.Bar, bool) {
	bar, ok := b[symbol+"|"+date.Format("2006-01-02")]
	if !ok {
		return order.Bar{}, false
	}
	bar.Symbol = symbol
	return bar, true
}

func e2eDay(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, calendar.NYSE)
}

func e2eAt(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 16, 0, 0, 0, calendar.NYSE)
}

func e2eFloat(v float64) *float64 {
	return &v
}

func e2eScenarioBars() e2eBars {
	return e2eBars{
		"AAPL|2024-01-02": {Timestamp: e2eDay(2024, 1, 2), Open: 98, High: 103, Low: 97, Close: 102, Volume: 1000},
		"AAPL|2024-01-03": {Timestamp: e2eDay(2024, 1, 3), Open: 102, High: 104, Low: 99, Close: 101, Volume: 1000},
		"AAPL|2024-01-04": {Timestamp: e2eDay(2024, 1, 4), Open: 118, High: 125, Low: 117, Close: 122, Volume: 1000},
		"MSFT|2024-01-05": {Timestamp: e2eDay(2024, 1, 5), Open: 49, High: 51, Low: 49, Close: 50, Volume: 1000},
		"MSFT|2024-01-08": {Timestamp: e2eDay(2024, 1, 8), Open: 54, High: 56, Low: 53, Close: 55, Volume: 1000},
		"MSFT|2024-01-09": {Timestamp: e2eDay(2024, 1, 9), Open: 59, High: 61, Low: 58, Close: 60, Volume: 1000},
		"NVDA|2024-01-10": {Timestamp: e2eDay(2024, 1, 10), Open: 52, High: 53, Low: 48, Close: 51, Volume: 1000},
		"NVDA|2024-01-11": {Timestamp: e2eDay(2024, 1, 11), Open: 58, High: 63, Low: 55, Close: 61, Volume: 1000},
		"NVDA|2024-01-12": {Timestamp: e2eDay(2024, 1, 12), Open: 61, High: 63, Low: 60, Close: 62, Volume: 1000},
	}
}

func e2eFixedStart() time.Time {
	return time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
}

func e2eFixedEnd() time.Time {
	return time.Date(2024, 1, 12, 23, 59, 0, 0, time.UTC)
}

// e2eNewAdapter builds the real adapter over a real SDK client with a
// short retry backoff so failure injection does not slow the test.
//
// Note: the run metadata is deliberately supplied with the same
// optional fields in both modes (including broker_account and
// ended_at) so the upsert key sets compare exactly. The real App
// derives mode-dependent metadata instead: live has broker_account and
// no ended_at, backtest has ended_at and a backtest_range meta entry.
// Here only mode differs.
func e2eNewAdapter(t *testing.T, baseURL, mode, key string) *tracker.Adapter {
	t.Helper()
	client := sdk.NewClient(sdk.Config{
		BaseURL:     baseURL,
		Key:         "e2e-api-key",
		Timeout:     2 * time.Second,
		Actor:       "framework",
		QueueSize:   64,
		MaxAttempts: 4,
		RetryBase:   time.Millisecond,
		RetryMax:    4 * time.Millisecond,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	end := e2eFixedEnd()
	a := tracker.New(tracker.Config{
		Client:        client,
		TrackerKey:    key,
		Mode:          mode,
		Name:          "parity",
		StrategyName:  "parity",
		RunID:         "parity-run-1",
		BrokerAccount: "DU777",
		BaseCurrency:  "USD",
		StartedAt:     e2eFixedStart(),
		EndedAt:       &end,
		Meta: map[string]any{
			"scenario": "e2e-parity",
			"config":   map[string]string{"max_positions": "3"},
		},
	})
	if !a.Enabled() {
		t.Fatal("e2e adapter is disabled")
	}
	return a
}

func e2eSubmit(t *testing.T, exec *execution.Broker, o order.Order) int {
	t.Helper()
	res, err := exec.Submit(context.Background(), o)
	if err != nil {
		t.Fatalf("submit %s: %v", o.ID, err)
	}
	id, err := strconv.Atoi(res.ID)
	if err != nil {
		t.Fatalf("submit %s: result id %q: %v", o.ID, res.ID, err)
	}
	return id
}

func e2eDeliverFill(t *testing.T, reg *fills.Registry, f fills.Fill) {
	t.Helper()
	body, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal fill %s: %v", f.ExecID, err)
	}
	req := httptest.NewRequest(http.MethodPost, "/fills", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	reg.Handler(logging.Nop()).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fill webhook %s status = %d, body=%s", f.ExecID, rec.Code, rec.Body.String())
	}
}

// e2eRunLivePath drives the live path end to end: orders go through the
// real execution.Broker to the fake live broker, fill reports arrive
// through the real fills.Registry webhook handler, and the adapter
// receives them via order.MultiSink alongside the recording sink.
func e2eRunLivePath(t *testing.T, srv *e2eServer, key string) (*e2eRecordingSink, time.Time, time.Time) {
	t.Helper()
	adapter := e2eNewAdapter(t, srv.srv.URL, "live", key)
	if err := adapter.Start(context.Background()); err != nil {
		t.Fatalf("start live adapter: %v", err)
	}
	defer func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("close live adapter: %v", err)
		}
	}()

	recorder := &e2eRecordingSink{}
	reg := fills.NewRegistry().WithSink(order.NewMultiSink(recorder, adapter))
	exec := execution.NewBroker(&e2eLiveBroker{}).
		WithFills(reg).
		WithOrderSink(order.NewMultiSink(adapter))

	// Bracket entry long: one entry fill, full protective exit leg.
	brkPerm := e2eSubmit(t, exec, order.Order{
		ID: "brk-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10,
		Type: order.Limit, Limit: e2eFloat(100), StopLoss: e2eFloat(90), TakeProfit: e2eFloat(120),
	})
	// Plain entry long and two plain exits (partial then final).
	plainEntryPerm := e2eSubmit(t, exec, order.Order{
		ID: "plain-1", Symbol: "MSFT", Side: order.Buy, Quantity: 8, Type: order.Market,
	})
	plainExit1Perm := e2eSubmit(t, exec, order.Order{
		ID: "plain-exit-1", Symbol: "MSFT", Side: order.Sell, Quantity: 3, Type: order.Market,
	})
	plainExit2Perm := e2eSubmit(t, exec, order.Order{
		ID: "plain-exit-2", Symbol: "MSFT", Side: order.Sell, Quantity: 5, Type: order.Market,
	})
	// Bracket entry long with a split exit leg (partial then final).
	brkPartPerm := e2eSubmit(t, exec, order.Order{
		ID: "brk-part", Symbol: "NVDA", Side: order.Buy, Quantity: 10,
		Type: order.Limit, Limit: e2eFloat(50), StopLoss: e2eFloat(45), TakeProfit: e2eFloat(60),
	})

	before := time.Now()
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: brkPerm, ExecID: "live-exec-1", Price: 100, Quantity: 10, OrderRef: "brk-1", Commission: 2.5,
	})
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: 9001, ExecID: "live-exec-2", Price: 120, Quantity: 10, OrderRef: "brk-1", Commission: 2.5,
	})
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: plainEntryPerm, ExecID: "live-exec-3", Price: 50, Quantity: 8, OrderRef: "plain-1", Commission: 2.0,
	})
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: plainExit1Perm, ExecID: "live-exec-4", Price: 55, Quantity: 3, OrderRef: "plain-exit-1", Commission: 0.75,
	})
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: plainExit2Perm, ExecID: "live-exec-5", Price: 60, Quantity: 5, OrderRef: "plain-exit-2", Commission: 1.25,
	})
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: brkPartPerm, ExecID: "live-exec-6", Price: 50, Quantity: 10, OrderRef: "brk-part", Commission: 2.5,
	})
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: 9002, ExecID: "live-exec-7", Price: 60, Quantity: 4, OrderRef: "brk-part", Commission: 1.0,
	})
	e2eDeliverFill(t, reg, fills.Fill{
		PermID: 9003, ExecID: "live-exec-8", Price: 62, Quantity: 6, OrderRef: "brk-part", Commission: 1.5,
	})
	after := time.Now()

	return recorder, before, after
}

// e2eRunBacktestPath drives the same logical orders and fills through
// the backtest mock broker. The mock has no native partial-fill support
// for bracket legs (its exit legs fill for the whole parent quantity),
// so the partial bracket exit is a synthetic simulation: the test
// narrows the resting take-profit leg to the partial quantity, lets it
// fill and cancel its sibling, then books the remaining quantity on the
// mock as a market exit carrying the same order reference (the shape a
// live exit-leg fill has).
func e2eRunBacktestPath(t *testing.T, srv *e2eServer, key string) *e2eRecordingSink {
	t.Helper()
	adapter := e2eNewAdapter(t, srv.srv.URL, "backtest", key)
	if err := adapter.Start(context.Background()); err != nil {
		t.Fatalf("start backtest adapter: %v", err)
	}
	defer func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("close backtest adapter: %v", err)
		}
	}()

	recorder := &e2eRecordingSink{}
	at := e2eAt(2024, 1, 2)
	clk := clock.NewBacktest(at)
	clk.Set(at)
	sess := clock.NewSession(clk, published.New())
	p := portfolio.NewBacktest(100_000)
	mb := mock.New(mock.Config{
		Portfolio:          p,
		Bars:               e2eScenarioBars(),
		Session:            sess,
		Fills:              order.NewMultiSink(recorder, adapter),
		CommissionPerShare: 0.25,
	})
	exec := execution.NewBroker(mb).WithOrderSink(order.NewMultiSink(adapter))
	ctx := context.Background()

	// Bracket entry long: fills on Jan 3 at 100, TP leg on Jan 4 at 120.
	e2eSubmit(t, exec, order.Order{
		ID: "brk-1", Symbol: "AAPL", Side: order.Buy, Quantity: 10,
		Type: order.Limit, Limit: e2eFloat(100), StopLoss: e2eFloat(90), TakeProfit: e2eFloat(120),
	})
	mb.AdvanceSession(e2eDay(2024, 1, 3))
	mb.AdvanceSession(e2eDay(2024, 1, 4))

	// Plain entry long and two plain exits (partial then final).
	clk.Set(e2eAt(2024, 1, 5))
	e2eSubmit(t, exec, order.Order{
		ID: "plain-1", Symbol: "MSFT", Side: order.Buy, Quantity: 8, Type: order.Market,
	})
	clk.Set(e2eAt(2024, 1, 8))
	e2eSubmit(t, exec, order.Order{
		ID: "plain-exit-1", Symbol: "MSFT", Side: order.Sell, Quantity: 3, Type: order.Market,
	})
	clk.Set(e2eAt(2024, 1, 9))
	e2eSubmit(t, exec, order.Order{
		ID: "plain-exit-2", Symbol: "MSFT", Side: order.Sell, Quantity: 5, Type: order.Market,
	})

	// Bracket entry long with a split exit leg (partial then final).
	e2eSubmit(t, exec, order.Order{
		ID: "brk-part", Symbol: "NVDA", Side: order.Buy, Quantity: 10,
		Type: order.Limit, Limit: e2eFloat(50), StopLoss: e2eFloat(45), TakeProfit: e2eFloat(60),
	})
	mb.AdvanceSession(e2eDay(2024, 1, 10))

	open, err := mb.GetOpenOrders(ctx)
	if err != nil {
		t.Fatalf("get open orders: %v", err)
	}
	tpID := 0
	for _, o := range open {
		if o.Symbol == "NVDA" && o.LmtPrice != nil && *o.LmtPrice == 60 && o.Action == "SELL" {
			tpID = o.OrderId
			break
		}
	}
	if tpID == 0 {
		t.Fatalf("take-profit leg not found in open orders: %+v", open)
	}
	partial := 4
	if _, err := mb.UpdateOrder(ctx, tpID, broker.UpdateOrderRequest{TotalQuantity: &partial}); err != nil {
		t.Fatalf("narrow TP leg: %v", err)
	}
	mb.AdvanceSession(e2eDay(2024, 1, 11))

	clk.Set(e2eAt(2024, 1, 12))
	if _, err := mb.PlaceMarketOrder(ctx, broker.MarketOrderRequest{
		OrderRequest: broker.OrderRequest{
			Contract:      broker.Contract{Symbol: "NVDA"},
			Action:        "SELL",
			TotalQuantity: 6,
			OrderRef:      "brk-part",
		},
	}, "manual-partial-exit-leg"); err != nil {
		t.Fatalf("book remaining exit leg: %v", err)
	}

	return recorder
}

// TestTrackerE2E_LiveBacktestParityReplayAndDedupe drives the same
// logical fills through the live webhook path and the backtest mock
// broker path against an idempotent test tracker API, checks the pushed
// payloads match in shape and values, checks retry dedupe, and replays
// both paths to prove no duplicates are appended.
func TestTrackerE2E_LiveBacktestParityReplayAndDedupe(t *testing.T) {
	srv := newE2EServer(t)
	// Record-then-fail once on one entry and one exit: the SDK retries
	// with the same external_id and the server dedupes.
	srv.failOnceOn("entry", "live-exec-1")
	srv.failOnceOn("exit", "live-exec-2")

	liveKey := "live:DU777:parity"
	btKey := "backtest:run-parity-1"

	liveRec, liveStart, liveEnd := e2eRunLivePath(t, srv, liveKey)
	e2eAssertRetryDedupe(t, srv, http.MethodPost, "/entries", "live-exec-1")
	e2eAssertRetryDedupe(t, srv, http.MethodPost, "/exits", "live-exec-2")
	if n := srv.recordCount("live-exec-1"); n != 1 {
		t.Errorf("entry live-exec-1 recorded %d times, want 1", n)
	}
	if n := srv.recordCount("live-exec-2"); n != 1 {
		t.Errorf("exit live-exec-2 recorded %d times, want 1", n)
	}

	btRec := e2eRunBacktestPath(t, srv, btKey)

	liveRefs := []string{"brk-1", "brk-1", "plain-1", "plain-exit-1", "plain-exit-2", "brk-part", "brk-part", "brk-part"}
	liveIDs := []string{
		"live-exec-1", "live-exec-2", "live-exec-3", "live-exec-4",
		"live-exec-5", "live-exec-6", "live-exec-7", "live-exec-8",
	}
	btIDs := []string{
		"bt:brk-1:1", "bt:brk-1:2", "bt:plain-1:3", "bt:plain-exit-1:4",
		"bt:plain-exit-2:5", "bt:brk-part:6", "bt:brk-part:7", "bt:brk-part:8",
	}
	e2eAssertRecorder(t, "live", liveRec, liveRefs, liveIDs)
	e2eAssertRecorder(t, "backtest", btRec, liveRefs, btIDs)

	e2eAssertUpsertParity(t, srv, liveKey, btKey)
	e2eAssertEventParity(t, srv, liveKey, btKey, liveStart, liveEnd)

	if entries, exits := srv.counts(liveKey); entries != 3 || exits != 5 {
		t.Fatalf("live tracker counts = %d entries / %d exits, want 3/5", entries, exits)
	}
	if entries, exits := srv.counts(btKey); entries != 3 || exits != 5 {
		t.Fatalf("backtest tracker counts = %d entries / %d exits, want 3/5", entries, exits)
	}

	before := srv.snapshotJSON()
	liveCreatesBefore := srv.captures(liveKey)
	btCreatesBefore := srv.captures(btKey)

	// Replay the live webhook sequence with the same tracker key and
	// the same exec ids. fills.Registry.forward stamps live fills with
	// time.Now(), so the replayed executed_at differs from the stored
	// one: the economic fingerprint mismatches and the real backend
	// answers 409 idempotency_conflict without appending.
	reqMark := len(srv.requestsSnapshot())
	liveReplay, _, _ := e2eRunLivePath(t, srv, liveKey)
	if got := len(liveReplay.snapshot()); got != 8 {
		t.Errorf("live replay delivered %d fills to the other sink, want 8", got)
	}
	liveReplayReqs := srv.requestsSnapshot()[reqMark:]
	e2eAssertReplayRequests(t, liveReplayReqs, http.StatusConflict)
	e2eAssertReplayBodies(t, "live", liveCreatesBefore, liveReplayReqs, true)
	e2eAssertStateUnchanged(t, "live replay", before, srv.snapshotJSON())

	// Re-drive the backtest with the same RunID/TrackerKey; mock fills
	// carry the same deterministic bt:<ref>:<seq> external ids and the
	// same session timestamps, so the fingerprint matches and every
	// create is a 200 replay.
	reqMark = len(srv.requestsSnapshot())
	btReplay := e2eRunBacktestPath(t, srv, btKey)
	if got := len(btReplay.snapshot()); got != 8 {
		t.Errorf("backtest replay delivered %d fills to the other sink, want 8", got)
	}
	btReplayReqs := srv.requestsSnapshot()[reqMark:]
	e2eAssertReplayRequests(t, btReplayReqs, http.StatusOK)
	e2eAssertReplayBodies(t, "backtest", btCreatesBefore, btReplayReqs, false)
	e2eAssertStateUnchanged(t, "backtest replay", before, srv.snapshotJSON())

	if entries, exits := srv.counts(liveKey); entries != 3 || exits != 5 {
		t.Errorf("after replay live tracker counts = %d/%d, want 3/5", entries, exits)
	}
	if entries, exits := srv.counts(btKey); entries != 3 || exits != 5 {
		t.Errorf("after replay backtest tracker counts = %d/%d, want 3/5", entries, exits)
	}
	e2eAssertRequestMetadata(t, srv.requestsSnapshot())
}

func e2eAssertRetryDedupe(t *testing.T, srv *e2eServer, method, suffix, externalID string) {
	t.Helper()
	attempts := e2eAttempts(srv.requestsSnapshot(), method, suffix, externalID)
	if len(attempts) != 2 {
		t.Fatalf("%s attempts for %s = %d, want 2 (500 then retried 200)", suffix, externalID, len(attempts))
	}
	if attempts[0].Status != http.StatusInternalServerError {
		t.Errorf("first attempt status = %d, want 500", attempts[0].Status)
	}
	if attempts[1].Status != http.StatusOK {
		t.Errorf("retry status = %d, want 200 (deduped existing)", attempts[1].Status)
	}
	if !bytes.Equal(attempts[0].Body, attempts[1].Body) {
		t.Error("retry body differs from the failed attempt")
	}
}

func e2eAttempts(reqs []e2eHTTPRecord, method, suffix, externalID string) []e2eHTTPRecord {
	var out []e2eHTTPRecord
	for _, r := range reqs {
		if r.Method != method || !strings.HasSuffix(r.Path, suffix) {
			continue
		}
		var body struct {
			ExternalID string `json:"external_id"`
		}
		if err := json.Unmarshal(r.Body, &body); err != nil {
			continue
		}
		if body.ExternalID == externalID {
			out = append(out, r)
		}
	}
	return out
}

func e2eAssertRecorder(t *testing.T, label string, rec *e2eRecordingSink, wantRefs, wantIDs []string) {
	t.Helper()
	got := rec.snapshot()
	if len(got) != len(wantRefs) {
		t.Fatalf("%s other sink received %d fills, want %d", label, len(got), len(wantRefs))
	}
	wantSides := []order.Side{order.Buy, order.Sell, order.Buy, order.Sell, order.Sell, order.Buy, order.Sell, order.Sell}
	wantQty := []float64{10, 10, 8, 3, 5, 10, 4, 6}
	wantPrice := []float64{100, 120, 50, 55, 60, 50, 60, 62}
	wantComm := []float64{2.5, 2.5, 2, 0.75, 1.25, 2.5, 1, 1.5}
	for i, f := range got {
		if f.OrderRef != wantRefs[i] || f.ExternalID != wantIDs[i] {
			t.Errorf("%s fill %d identity = ref %q id %q, want %q %q",
				label, i, f.OrderRef, f.ExternalID, wantRefs[i], wantIDs[i])
		}
		if f.Side != wantSides[i] || f.Quantity != wantQty[i] ||
			f.Price != wantPrice[i] || f.Commission != wantComm[i] {
			t.Errorf("%s fill %d = %+v, want side %v qty %v price %v commission %v",
				label, i, f, wantSides[i], wantQty[i], wantPrice[i], wantComm[i])
		}
		if f.Time.IsZero() {
			t.Errorf("%s fill %d has zero time", label, i)
		}
	}
}

func e2eSortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func e2eDecodeMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode payload %s: %v", body, err)
	}
	return m
}

func e2eAssertUpsertParity(t *testing.T, srv *e2eServer, liveKey, btKey string) {
	t.Helper()
	live := e2eDecodeMap(t, srv.upsertBody(liveKey))
	bt := e2eDecodeMap(t, srv.upsertBody(btKey))

	if live["mode"] != "live" {
		t.Errorf("live upsert mode = %v, want live", live["mode"])
	}
	if bt["mode"] != "backtest" {
		t.Errorf("backtest upsert mode = %v, want backtest", bt["mode"])
	}
	if !reflect.DeepEqual(e2eSortedKeys(live), e2eSortedKeys(bt)) {
		t.Errorf("upsert key sets differ: live=%v backtest=%v", e2eSortedKeys(live), e2eSortedKeys(bt))
	}

	expected := map[string]any{
		"mode":           "<mode>",
		"name":           "parity",
		"strategy_name":  "parity",
		"run_id":         "parity-run-1",
		"broker_account": "DU777",
		"base_currency":  "USD",
		"started_at":     e2eFixedStart().Format(time.RFC3339),
		"ended_at":       e2eFixedEnd().Format(time.RFC3339),
		"meta": map[string]any{
			"scenario": "e2e-parity",
			"config":   map[string]any{"max_positions": "3"},
		},
	}
	if !reflect.DeepEqual(e2eSortedKeys(live), e2eSortedKeys(expected)) {
		t.Errorf("upsert keys = %v, want %v", e2eSortedKeys(live), e2eSortedKeys(expected))
	}
	normalize := func(m map[string]any) map[string]any {
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[k] = v
		}
		out["mode"] = "<mode>"
		return out
	}
	ln, bn := normalize(live), normalize(bt)
	if !reflect.DeepEqual(ln, bn) {
		t.Errorf("normalized upsert payloads differ:\nlive:     %#v\nbacktest: %#v", ln, bn)
	}
	if !reflect.DeepEqual(ln, expected) {
		t.Errorf("normalized upsert = %#v, want %#v", ln, expected)
	}
}

func e2eNormalizeCreate(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	out["source"] = "<source>"
	out["external_id"] = "<external_id>"
	out["executed_at"] = "<time>"
	return out
}

func e2eAssertEventParity(t *testing.T, srv *e2eServer, liveKey, btKey string, liveStart, liveEnd time.Time) {
	t.Helper()
	liveCreates := srv.captures(liveKey)
	btCreates := srv.captures(btKey)
	if len(liveCreates) != 8 || len(btCreates) != 8 {
		t.Fatalf("captured creates = %d live / %d backtest, want 8/8", len(liveCreates), len(btCreates))
	}

	expectedKinds := []string{"entry", "exit", "entry", "exit", "exit", "entry", "exit", "exit"}
	expectedLiveIDs := []string{
		"live-exec-1", "live-exec-2", "live-exec-3", "live-exec-4",
		"live-exec-5", "live-exec-6", "live-exec-7", "live-exec-8",
	}
	expectedBacktestIDs := []string{
		"bt:brk-1:1", "bt:brk-1:2", "bt:plain-1:3", "bt:plain-exit-1:4",
		"bt:plain-exit-2:5", "bt:brk-part:6", "bt:brk-part:7", "bt:brk-part:8",
	}
	expectedTimes := []time.Time{
		e2eDay(2024, 1, 3), e2eDay(2024, 1, 4),
		e2eDay(2024, 1, 5), e2eDay(2024, 1, 8), e2eDay(2024, 1, 9),
		e2eDay(2024, 1, 10), e2eDay(2024, 1, 11), e2eDay(2024, 1, 12),
	}
	expected := []map[string]any{
		{
			"symbol": "AAPL", "side": "LONG", "quantity": 10.0, "price": 100.0,
			"executed_at": "<time>", "commission": 2.5,
			"stop_loss": 90.0, "take_profit": 120.0,
			"order_ref": "brk-1", "external_id": "<external_id>", "source": "<source>",
		},
		{
			"quantity": 10.0, "price": 120.0, "executed_at": "<time>", "commission": 2.5,
			"external_id": "<external_id>", "order_ref": "brk-1", "symbol": "AAPL", "source": "<source>",
		},
		{
			"symbol": "MSFT", "side": "LONG", "quantity": 8.0, "price": 50.0,
			"executed_at": "<time>", "commission": 2.0,
			"order_ref": "plain-1", "external_id": "<external_id>", "source": "<source>",
		},
		{
			"quantity": 3.0, "price": 55.0, "executed_at": "<time>", "commission": 0.75,
			"external_id": "<external_id>", "symbol": "MSFT", "reason": "MANUAL", "source": "<source>",
		},
		{
			"quantity": 5.0, "price": 60.0, "executed_at": "<time>", "commission": 1.25,
			"external_id": "<external_id>", "symbol": "MSFT", "reason": "MANUAL", "source": "<source>",
		},
		{
			"symbol": "NVDA", "side": "LONG", "quantity": 10.0, "price": 50.0,
			"executed_at": "<time>", "commission": 2.5,
			"stop_loss": 45.0, "take_profit": 60.0,
			"order_ref": "brk-part", "external_id": "<external_id>", "source": "<source>",
		},
		{
			"quantity": 4.0, "price": 60.0, "executed_at": "<time>", "commission": 1.0,
			"external_id": "<external_id>", "order_ref": "brk-part", "symbol": "NVDA", "source": "<source>",
		},
		{
			"quantity": 6.0, "price": 62.0, "executed_at": "<time>", "commission": 1.5,
			"external_id": "<external_id>", "order_ref": "brk-part", "symbol": "NVDA", "source": "<source>",
		},
	}

	for i := range liveCreates {
		lm := e2eDecodeMap(t, liveCreates[i].Body)
		bm := e2eDecodeMap(t, btCreates[i].Body)
		if liveCreates[i].Kind != expectedKinds[i] || btCreates[i].Kind != expectedKinds[i] {
			t.Fatalf("event %d kind = %s live / %s backtest, want %s",
				i, liveCreates[i].Kind, btCreates[i].Kind, expectedKinds[i])
		}

		liveKeys := e2eSortedKeys(lm)
		btKeys := e2eSortedKeys(bm)
		if !reflect.DeepEqual(liveKeys, btKeys) {
			t.Errorf("event %d key sets differ: live=%v backtest=%v", i, liveKeys, btKeys)
		}
		if !reflect.DeepEqual(liveKeys, e2eSortedKeys(expected[i])) {
			t.Errorf("event %d keys = %v, want %v", i, liveKeys, e2eSortedKeys(expected[i]))
		}

		if lm["source"] != "live" {
			t.Errorf("event %d live source = %v, want live", i, lm["source"])
		}
		if bm["source"] != "backtest" {
			t.Errorf("event %d backtest source = %v, want backtest", i, bm["source"])
		}
		if lm["external_id"] != expectedLiveIDs[i] {
			t.Errorf("event %d live external_id = %v, want %q", i, lm["external_id"], expectedLiveIDs[i])
		}
		if bm["external_id"] != expectedBacktestIDs[i] {
			t.Errorf("event %d backtest external_id = %v, want %q", i, bm["external_id"], expectedBacktestIDs[i])
		}

		liveTime, ok := lm["executed_at"].(string)
		if !ok {
			t.Fatalf("event %d live executed_at = %#v, want string", i, lm["executed_at"])
		}
		lt, err := time.Parse(time.RFC3339Nano, liveTime)
		if err != nil {
			t.Fatalf("event %d live executed_at %q: %v", i, liveTime, err)
		}
		if lt.Before(liveStart.Add(-2*time.Second)) || lt.After(liveEnd.Add(2*time.Second)) {
			t.Errorf("event %d live executed_at %v outside webhook window [%v, %v]", i, lt, liveStart, liveEnd)
		}

		btTime, ok := bm["executed_at"].(string)
		if !ok {
			t.Fatalf("event %d backtest executed_at = %#v, want string", i, bm["executed_at"])
		}
		btTimeParsed, err := time.Parse(time.RFC3339Nano, btTime)
		if err != nil {
			t.Fatalf("event %d backtest executed_at %q: %v", i, btTime, err)
		}
		if !btTimeParsed.Equal(expectedTimes[i]) {
			t.Errorf("event %d backtest executed_at = %v, want %v", i, btTimeParsed, expectedTimes[i])
		}

		ln := e2eNormalizeCreate(lm)
		bn := e2eNormalizeCreate(bm)
		if !reflect.DeepEqual(ln, bn) {
			t.Errorf("event %d normalized payloads differ:\nlive:     %#v\nbacktest: %#v", i, ln, bn)
		}
		if !reflect.DeepEqual(ln, expected[i]) {
			t.Errorf("event %d normalized payload = %#v, want %#v", i, ln, expected[i])
		}

		// Reason semantics are covered by the key/value comparison above;
		// keep the explicit bracket vs plain assertions readable.
		if expectedKinds[i] == "exit" {
			_, hasRef := lm["order_ref"]
			_, hasReason := lm["reason"]
			isBracket := strings.HasPrefix(expectedLiveIDs[i], "live-exec-") &&
				(expectedLiveIDs[i] == "live-exec-2" || expectedLiveIDs[i] == "live-exec-7" || expectedLiveIDs[i] == "live-exec-8")
			if isBracket {
				if !hasRef || hasReason {
					t.Errorf("event %d bracket exit has order_ref=%v reason=%v, want ref present and reason omitted",
						i, hasRef, hasReason)
				}
			} else if hasRef || lm["reason"] != "MANUAL" {
				t.Errorf("event %d plain exit order_ref=%v reason=%v, want no ref and MANUAL", i, hasRef, lm["reason"])
			}
		}
	}
}

func e2eAssertReplayRequests(t *testing.T, reqs []e2eHTTPRecord, wantCreateStatus int) {
	t.Helper()
	if len(reqs) == 0 {
		t.Fatal("replay made no requests")
	}
	creates := 0
	for i, r := range reqs {
		if r.Method == http.MethodPost &&
			(strings.HasSuffix(r.Path, "/entries") || strings.HasSuffix(r.Path, "/exits")) {
			creates++
			if r.Status != wantCreateStatus {
				t.Errorf("replay create %d %s %s status = %d, want %d",
					i, r.Method, r.Path, r.Status, wantCreateStatus)
			}
			continue
		}
		if r.Status != http.StatusOK {
			t.Errorf("replay request %d %s %s status = %d, want 200", i, r.Method, r.Path, r.Status)
		}
	}
	if creates != 8 {
		t.Errorf("replay create requests = %d, want 8", creates)
	}
}

// e2eAssertReplayBodies compares every replay create body with the
// original pushed payload. Live replay bodies differ only in
// executed_at (time.Now at webhook arrival); backtest replay bodies are
// identical.
func e2eAssertReplayBodies(t *testing.T, label string, originals []e2eCapture, reqs []e2eHTTPRecord, maskTimestamp bool) {
	t.Helper()
	var creates []e2eHTTPRecord
	for _, r := range reqs {
		if r.Method == http.MethodPost &&
			(strings.HasSuffix(r.Path, "/entries") || strings.HasSuffix(r.Path, "/exits")) {
			creates = append(creates, r)
		}
	}
	if len(creates) != len(originals) {
		t.Fatalf("%s replay creates = %d, want %d", label, len(creates), len(originals))
	}
	for i := range originals {
		orig := e2eDecodeMap(t, originals[i].Body)
		replay := e2eDecodeMap(t, creates[i].Body)
		if maskTimestamp {
			orig = e2eMaskExecutedAt(orig)
			replay = e2eMaskExecutedAt(replay)
		}
		if !reflect.DeepEqual(orig, replay) {
			t.Errorf("%s replay create %d body differs from original:\norig:   %#v\nreplay: %#v", label, i, orig, replay)
		}
	}
}

func e2eMaskExecutedAt(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	out["executed_at"] = "<time>"
	return out
}

func e2eAssertRequestMetadata(t *testing.T, reqs []e2eHTTPRecord) {
	t.Helper()
	seeds := 0
	for i, r := range reqs {
		if r.Actor != "framework" {
			t.Errorf("request %d %s %s X-Actor = %q, want framework", i, r.Method, r.Path, r.Actor)
		}
		if r.APIKey != "e2e-api-key" {
			t.Errorf("request %d %s %s X-API-Key = %q, want e2e-api-key", i, r.Method, r.Path, r.APIKey)
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/entries") {
			seeds++
			if r.RawQuery != "status=OPEN%2CPARTIALLY_CLOSED" {
				t.Errorf("seed request %s query = %q, want status=OPEN%%2CPARTIALLY_CLOSED", r.Path, r.RawQuery)
			}
		}
	}
	if seeds < 4 {
		t.Errorf("seed GET requests = %d, want at least 4 (live/backtest first runs and replays)", seeds)
	}
}

func e2eAssertStateUnchanged(t *testing.T, label string, before, after []byte) {
	t.Helper()
	if !bytes.Equal(before, after) {
		t.Errorf("%s changed server state:\nbefore=%s\nafter=%s", label, before, after)
	}
}
