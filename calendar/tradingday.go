package calendar

import "time"

// MaxTradingDaySearchDays bounds how far a trading-day search walks.
//
// The search is over calendar days, not sessions. The exchange's own
// calendar trades every week, so a fortnight is more than it needs, but
// a strategy may replace the trading days with a schedule of its own -
// monthly or quarterly rebalancing, say - and then two trading days can
// be a season apart.
//
// A year is enough for any schedule a strategy is likely to name: a
// monthly calendar leaves a gap of a month, a quarterly one a quarter,
// and both are covered with room to spare. It also keeps the search
// finite: a calendar that names no trading day at all within a year is
// broken, and the search gives up rather than looking forever.
const MaxTradingDaySearchDays = 366

// NextTradingDay returns the first trading day strictly after the given
// date.
//
// The predicate is the trading-day question the caller asked: the
// exchange's own calendar, or the schedule a strategy named.
//
// It looks ahead at most MaxTradingDaySearchDays calendar days. If the
// predicate names no trading day in that window the returned date is
// the last day the search looked at, which is not a trading day: the
// calendar cannot answer, and the framework does not invent a session.
func NextTradingDay(tradingDay func(time.Time) bool, date time.Time) time.Time {
	for i := 1; i <= MaxTradingDaySearchDays; i++ {
		candidate := date.AddDate(0, 0, i)
		if tradingDay(candidate) {
			return candidate
		}
	}
	return date.AddDate(0, 0, MaxTradingDaySearchDays)
}

// PreviousTradingDay returns the most recent trading day strictly
// before the given date.
//
// The predicate is the trading-day question the caller asked: the
// exchange's own calendar, or the schedule a strategy named.
//
// It looks back at most MaxTradingDaySearchDays calendar days. If the
// predicate names no trading day in that window the returned date is
// the last day the search looked at, which is not a trading day.
func PreviousTradingDay(tradingDay func(time.Time) bool, date time.Time) time.Time {
	for i := 1; i <= MaxTradingDaySearchDays; i++ {
		candidate := date.AddDate(0, 0, -i)
		if tradingDay(candidate) {
			return candidate
		}
	}
	return date.AddDate(0, 0, -MaxTradingDaySearchDays)
}
