package execution

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/marcuspeh/trading-framework/order"
)

// idempotencyKey returns the key sent to the broker with an order.
//
// A strategy that gives its orders ids gets real idempotency: the same
// order submitted twice carries the same key, so the broker returns
// the first response instead of placing it twice. An order with no id
// gets a fresh key each time, because nothing identifies it.
//
// The key is derived rather than being the strategy's id verbatim,
// because the broker's idempotency cache is shared across the market,
// limit and bracket endpoints: the same id used for two different
// order types would otherwise return the first response to the second
// call.
//
// The key should be logged. When a request times out the broker may or
// may not have accepted the order, and the key is what lets a human
// reconcile the two.
func idempotencyKey(o order.Order) (string, error) {
	if o.ID == "" {
		// Nothing identifies the order, so nothing can make a repeat
		// of it recognisable as the same submission.
		return randomKey()
	}
	// A strategy that gives its orders ids gets real idempotency: the
	// same order submitted twice carries the same key, and the broker
	// returns the first response rather than placing it twice.
	//
	// The key covers the order's terms, not only its id and type: the
	// same id used for a different order must not collide with the
	// first one in the broker's idempotency cache.
	sum := sha256.Sum256([]byte(keyMaterial(o)))
	return hex.EncodeToString(sum[:16]), nil
}

// keyMaterial renders the order fields an idempotency key is derived
// from.
func keyMaterial(o order.Order) string {
	price := func(p *float64) string {
		if p == nil {
			return "-"
		}
		return strconv.FormatFloat(*p, 'g', -1, 64)
	}
	return strings.Join([]string{
		o.ID,
		orderTypeName(o),
		o.Symbol,
		o.Side.String(),
		strconv.FormatFloat(o.Quantity, 'g', -1, 64),
		price(o.Limit),
		price(o.TakeProfit),
		price(o.StopLoss),
		o.TimeInForce(),
		strconv.FormatBool(o.OutsideRTH),
	}, "|")
}

// orderTypeName renders an order type for the idempotency key.
func orderTypeName(o order.Order) string {
	switch {
	case o.IsBracket():
		return "bracket"
	case o.Type == order.Market:
		return "market"
	default:
		return "limit"
	}
}

// randomKey returns a fresh 128-bit hex key.
func randomKey() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("execution: generating idempotency key: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}
