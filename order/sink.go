package order

// MultiSink fans fills and orders out to several sinks.
//
// A sink may implement FillSink, OrderSink or both; each event is
// delivered only to the sinks that implement the matching interface.
// Nil sinks are skipped, and a sink that panics is recovered so the
// remaining sinks still receive the event. The recovered panic is
// swallowed by design: the order package has no logger, and importing
// one would create an import cycle.
//
// It is safe for concurrent use as long as its sinks are. The zero
// value is usable and discards every event.
type MultiSink struct {
	sinks []any
}

// Compile-time proof that MultiSink forwards both event kinds.
var (
	_ FillSink  = (*MultiSink)(nil)
	_ OrderSink = (*MultiSink)(nil)
)

// NewMultiSink returns a sink that forwards fills and orders to every
// non-nil sink given.
func NewMultiSink(sinks ...any) *MultiSink {
	out := make([]any, 0, len(sinks))
	for _, s := range sinks {
		if s == nil {
			continue
		}
		out = append(out, s)
	}
	return &MultiSink{sinks: out}
}

// OnFill forwards a fill to every sink that receives fills.
func (m *MultiSink) OnFill(f Fill) {
	if m == nil {
		return
	}
	for _, s := range m.sinks {
		sink, ok := s.(FillSink)
		if !ok {
			continue
		}
		forwardFill(sink, f)
	}
}

// OnOrder forwards an order to every sink that receives orders.
func (m *MultiSink) OnOrder(o Order) {
	if m == nil {
		return
	}
	for _, s := range m.sinks {
		sink, ok := s.(OrderSink)
		if !ok {
			continue
		}
		forwardOrder(sink, o)
	}
}

// forwardFill hands a fill to one sink, recovering a panic so the other
// sinks are still told.
func forwardFill(sink FillSink, f Fill) {
	defer func() { _ = recover() }()
	sink.OnFill(f)
}

// forwardOrder hands an order to one sink, recovering a panic so the
// other sinks are still told.
func forwardOrder(sink OrderSink, o Order) {
	defer func() { _ = recover() }()
	sink.OnOrder(o)
}
