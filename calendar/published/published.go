// Package published is a calendar.Provider backed by the published
// NYSE holiday and early-close calendars.
//
// It exists for the framework's own tests and examples, and for a
// strategy that needs a calendar without a running market-data-service.
// The dates below are the exchange's published schedules - there are no
// rules here, only the dates the NYSE published.
//
// A live strategy should use calendar.NewService instead, so it
// trades on the exchange's current schedule rather than a copy of one
// that was published years ago.
//
// The provider covers 2005 through 2029 and refuses the years it does
// not, so a test that wanders outside the published range fails loudly
// instead of being answered by a guess.
package published

import (
	"fmt"
	"time"

	"github.com/marcuspeh/trading-framework/calendar"
)

// Session times, in ET. The NYSE equity session opens at 09:30 and
// closes at 16:00, or 13:00 on a day it closes early.
const (
	openHour         = 9
	openMinute       = 30
	closeHour        = 16
	closeMinute      = 0
	earlyCloseHour   = 13
	earlyCloseMinute = 0
)

// holidays lists the full closures, by year.
//
// Source: the exchange calendar the market-data-service serves, which
// is the NYSE's published schedule.
var holidays = map[int][]string{
	2005: {
		"2005-01-17", // MLK Day
		"2005-02-21", // Washington's Birthday
		"2005-03-25", // Good Friday
		"2005-05-30", // Memorial Day
		"2005-07-04", // Independence Day
		"2005-09-05", // Labor Day
		"2005-11-24", // Thanksgiving
		"2005-12-26", // Christmas Day observed (December 25 is a Sunday)
	},
	2006: {
		"2006-01-02", // New Year's Day observed (January 1 is a Sunday)
		"2006-01-16", // MLK Day
		"2006-02-20", // Washington's Birthday
		"2006-04-14", // Good Friday
		"2006-05-29", // Memorial Day
		"2006-07-04", // Independence Day
		"2006-09-04", // Labor Day
		"2006-11-23", // Thanksgiving
		"2006-12-25", // Christmas Day
	},
	2007: {
		"2007-01-01", // New Year's Day
		"2007-01-02", // National day of mourning for President Ford
		"2007-01-15", // MLK Day
		"2007-02-19", // Washington's Birthday
		"2007-04-06", // Good Friday
		"2007-05-28", // Memorial Day
		"2007-07-04", // Independence Day
		"2007-09-03", // Labor Day
		"2007-11-22", // Thanksgiving
		"2007-12-25", // Christmas Day
	},
	2008: {
		"2008-01-01", // New Year's Day
		"2008-01-21", // MLK Day
		"2008-02-18", // Washington's Birthday
		"2008-03-21", // Good Friday
		"2008-05-26", // Memorial Day
		"2008-07-04", // Independence Day
		"2008-09-01", // Labor Day
		"2008-11-27", // Thanksgiving
		"2008-12-25", // Christmas Day
	},
	2009: {
		"2009-01-01", // New Year's Day
		"2009-01-19", // MLK Day
		"2009-02-16", // Washington's Birthday
		"2009-04-10", // Good Friday
		"2009-05-25", // Memorial Day
		"2009-07-03", // Independence Day observed (July 4 is a Saturday)
		"2009-09-07", // Labor Day
		"2009-11-26", // Thanksgiving
		"2009-12-25", // Christmas Day
	},
	2010: {
		"2010-01-01", // New Year's Day
		"2010-01-18", // MLK Day
		"2010-02-15", // Washington's Birthday
		"2010-04-02", // Good Friday
		"2010-05-31", // Memorial Day
		"2010-07-05", // Independence Day observed (July 4 is a Sunday)
		"2010-09-06", // Labor Day
		"2010-11-25", // Thanksgiving
		"2010-12-24", // Christmas Day observed (December 25 is a Saturday)
	},
	2011: {
		"2011-01-17", // MLK Day
		"2011-02-21", // Washington's Birthday
		"2011-04-22", // Good Friday
		"2011-05-30", // Memorial Day
		"2011-07-04", // Independence Day
		"2011-09-05", // Labor Day
		"2011-11-24", // Thanksgiving
		"2011-12-26", // Christmas Day observed (December 25 is a Sunday)
	},
	2012: {
		"2012-01-02", // New Year's Day observed (January 1 is a Sunday)
		"2012-01-16", // MLK Day
		"2012-02-20", // Washington's Birthday
		"2012-04-06", // Good Friday
		"2012-05-28", // Memorial Day
		"2012-07-04", // Independence Day
		"2012-09-03", // Labor Day
		"2012-10-29", // Hurricane Sandy
		"2012-10-30", // Hurricane Sandy
		"2012-11-22", // Thanksgiving
		"2012-12-25", // Christmas Day
	},
	2013: {
		"2013-01-01", // New Year's Day
		"2013-01-21", // MLK Day
		"2013-02-18", // Washington's Birthday
		"2013-03-29", // Good Friday
		"2013-05-27", // Memorial Day
		"2013-07-04", // Independence Day
		"2013-09-02", // Labor Day
		"2013-11-28", // Thanksgiving
		"2013-12-25", // Christmas Day
	},
	2014: {
		"2014-01-01", // New Year's Day
		"2014-01-20", // MLK Day
		"2014-02-17", // Washington's Birthday
		"2014-04-18", // Good Friday
		"2014-05-26", // Memorial Day
		"2014-07-04", // Independence Day
		"2014-09-01", // Labor Day
		"2014-11-27", // Thanksgiving
		"2014-12-25", // Christmas Day
	},
	2015: {
		"2015-01-01", // New Year's Day
		"2015-01-19", // MLK Day
		"2015-02-16", // Washington's Birthday
		"2015-04-03", // Good Friday
		"2015-05-25", // Memorial Day
		"2015-07-03", // Independence Day observed (July 4 is a Saturday)
		"2015-09-07", // Labor Day
		"2015-11-26", // Thanksgiving
		"2015-12-25", // Christmas Day
	},
	2016: {
		"2016-01-01", // New Year's Day
		"2016-01-18", // MLK Day
		"2016-02-15", // Washington's Birthday
		"2016-03-25", // Good Friday
		"2016-05-30", // Memorial Day
		"2016-07-04", // Independence Day
		"2016-09-05", // Labor Day
		"2016-11-24", // Thanksgiving
		"2016-12-26", // Christmas Day observed (December 25 is a Sunday)
	},
	2017: {
		"2017-01-02", // New Year's Day observed (January 1 is a Sunday)
		"2017-01-16", // MLK Day
		"2017-02-20", // Washington's Birthday
		"2017-04-14", // Good Friday
		"2017-05-29", // Memorial Day
		"2017-07-04", // Independence Day
		"2017-09-04", // Labor Day
		"2017-11-23", // Thanksgiving
		"2017-12-25", // Christmas Day
	},
	2018: {
		"2018-01-01", // New Year's Day
		"2018-01-15", // MLK Day
		"2018-02-19", // Washington's Birthday
		"2018-03-30", // Good Friday
		"2018-05-28", // Memorial Day
		"2018-07-04", // Independence Day
		"2018-09-03", // Labor Day
		"2018-11-22", // Thanksgiving
		"2018-12-05", // National day of mourning for President George H.W. Bush
		"2018-12-25", // Christmas Day
	},
	2019: {
		"2019-01-01", // New Year's Day
		"2019-01-21", // MLK Day
		"2019-02-18", // Washington's Birthday
		"2019-04-19", // Good Friday
		"2019-05-27", // Memorial Day
		"2019-07-04", // Independence Day
		"2019-09-02", // Labor Day
		"2019-11-28", // Thanksgiving
		"2019-12-25", // Christmas Day
	},
	2020: {
		"2020-01-01", // New Year's Day
		"2020-01-20", // MLK Day
		"2020-02-17", // Washington's Birthday
		"2020-04-10", // Good Friday
		"2020-05-25", // Memorial Day
		"2020-07-03", // Independence Day observed (July 4 is a Saturday)
		"2020-09-07", // Labor Day
		"2020-11-26", // Thanksgiving
		"2020-12-25", // Christmas Day
	},
	2021: {
		"2021-01-01", // New Year's Day
		"2021-01-18", // MLK Day
		"2021-02-15", // Washington's Birthday
		"2021-04-02", // Good Friday
		"2021-05-31", // Memorial Day
		"2021-07-05", // Independence Day observed (July 4 is a Sunday)
		"2021-09-06", // Labor Day
		"2021-11-25", // Thanksgiving
		"2021-12-24", // Christmas Day observed (December 25 is a Saturday)
	},
	2022: {
		"2022-01-17", // MLK Day
		"2022-02-21", // Washington's Birthday
		"2022-04-15", // Good Friday
		"2022-05-30", // Memorial Day
		"2022-06-20", // Juneteenth observed (June 19 is a Sunday)
		"2022-07-04", // Independence Day
		"2022-09-05", // Labor Day
		"2022-11-24", // Thanksgiving
		"2022-12-26", // Christmas Day observed (December 25 is a Sunday)
	},
	2023: {
		"2023-01-02", // New Year's Day observed (January 1 is a Sunday)
		"2023-01-16", // MLK Day
		"2023-02-20", // Washington's Birthday
		"2023-04-07", // Good Friday
		"2023-05-29", // Memorial Day
		"2023-06-19", // Juneteenth
		"2023-07-04", // Independence Day
		"2023-09-04", // Labor Day
		"2023-11-23", // Thanksgiving
		"2023-12-25", // Christmas Day
	},
	2024: {
		"2024-01-01", // New Year's Day
		"2024-01-15", // MLK Day
		"2024-02-19", // Washington's Birthday
		"2024-03-29", // Good Friday
		"2024-05-27", // Memorial Day
		"2024-06-19", // Juneteenth
		"2024-07-04", // Independence Day
		"2024-09-02", // Labor Day
		"2024-11-28", // Thanksgiving
		"2024-12-25", // Christmas Day
	},
	2025: {
		"2025-01-01", // New Year's Day
		"2025-01-09", // National day of mourning for President Carter
		"2025-01-20", // MLK Day
		"2025-02-17", // Washington's Birthday
		"2025-04-18", // Good Friday
		"2025-05-26", // Memorial Day
		"2025-06-19", // Juneteenth
		"2025-07-04", // Independence Day
		"2025-09-01", // Labor Day
		"2025-11-27", // Thanksgiving
		"2025-12-25", // Christmas Day
	},
	2026: {
		"2026-01-01", // New Year's Day
		"2026-01-19", // MLK Day
		"2026-02-16", // Washington's Birthday
		"2026-04-03", // Good Friday
		"2026-05-25", // Memorial Day
		"2026-06-19", // Juneteenth
		"2026-07-03", // Independence Day observed (July 4 is a Saturday)
		"2026-09-07", // Labor Day
		"2026-11-26", // Thanksgiving
		"2026-12-25", // Christmas Day
	},
	2027: {
		"2027-01-01", // New Year's Day
		"2027-01-18", // MLK Day
		"2027-02-15", // Washington's Birthday
		"2027-03-26", // Good Friday
		"2027-05-31", // Memorial Day
		"2027-06-18", // Juneteenth observed (June 19 is a Saturday)
		"2027-07-05", // Independence Day observed (July 4 is a Sunday)
		"2027-09-06", // Labor Day
		"2027-11-25", // Thanksgiving
		"2027-12-24", // Christmas Day observed (December 25 is a Saturday)
	},
	2028: {
		"2028-01-17", // MLK Day
		"2028-02-21", // Washington's Birthday
		"2028-04-14", // Good Friday
		"2028-05-29", // Memorial Day
		"2028-06-19", // Juneteenth
		"2028-07-04", // Independence Day
		"2028-09-04", // Labor Day
		"2028-11-23", // Thanksgiving
		"2028-12-25", // Christmas Day
	},
	2029: {
		"2029-01-01", // New Year's Day
		"2029-01-15", // MLK Day
		"2029-02-19", // Washington's Birthday
		"2029-03-30", // Good Friday
		"2029-05-28", // Memorial Day
		"2029-06-19", // Juneteenth
		"2029-07-04", // Independence Day
		"2029-09-03", // Labor Day
		"2029-11-22", // Thanksgiving
		"2029-12-25", // Christmas Day
	},
}

// earlyCloses lists the days the session ended at 13:00 ET.
//
// Source: the NYSE holiday and early closings calendars.
var earlyCloses = map[int][]string{
	2005: {
		"2005-11-25", // Friday after Thanksgiving
	},
	2006: {
		"2006-07-03", // Day before Independence Day
		"2006-11-24", // Friday after Thanksgiving
	},
	2007: {
		"2007-07-03", // Day before Independence Day
		"2007-11-23", // Friday after Thanksgiving
		"2007-12-24", // Christmas Eve
	},
	2008: {
		"2008-07-03", // Day before Independence Day
		"2008-11-28", // Friday after Thanksgiving
		"2008-12-24", // Christmas Eve
	},
	2009: {
		"2009-11-27", // Friday after Thanksgiving
		"2009-12-24", // Christmas Eve
	},
	2010: {
		"2010-11-26", // Friday after Thanksgiving
	},
	2011: {
		"2011-11-25", // Friday after Thanksgiving
	},
	2012: {
		"2012-07-03", // Day before Independence Day
		"2012-11-23", // Friday after Thanksgiving
		"2012-12-24", // Christmas Eve
	},
	2013: {
		"2013-07-03", // Day before Independence Day
		"2013-11-29", // Friday after Thanksgiving
		"2013-12-24", // Christmas Eve
	},
	2014: {
		"2014-07-03", // Day before Independence Day
		"2014-11-28", // Friday after Thanksgiving
		"2014-12-24", // Christmas Eve
	},
	2015: {
		"2015-11-27", // Friday after Thanksgiving
		"2015-12-24", // Christmas Eve
	},
	2016: {
		"2016-11-25", // Friday after Thanksgiving
	},
	2017: {
		"2017-07-03", // Day before Independence Day
		"2017-11-24", // Friday after Thanksgiving
	},
	2018: {
		"2018-07-03", // Day before Independence Day
		"2018-11-23", // Friday after Thanksgiving
		"2018-12-24", // Christmas Eve
	},
	2019: {
		"2019-07-03", // Day before Independence Day
		"2019-11-29", // Friday after Thanksgiving
		"2019-12-24", // Christmas Eve
	},
	2020: {
		"2020-11-27", // Friday after Thanksgiving
		"2020-12-24", // Christmas Eve
	},
	2021: {
		"2021-11-26", // Friday after Thanksgiving
	},
	2022: {
		"2022-11-25", // Friday after Thanksgiving
	},
	2023: {
		"2023-07-03", // Day before Independence Day
		"2023-11-24", // Friday after Thanksgiving
	},
	2024: {
		"2024-07-03", // Day before Independence Day
		"2024-11-29", // Friday after Thanksgiving
		"2024-12-24", // Christmas Eve
	},
	2025: {
		"2025-07-03", // Day before Independence Day
		"2025-11-28", // Friday after Thanksgiving
		"2025-12-24", // Christmas Eve
	},
	2026: {
		"2026-11-27", // Friday after Thanksgiving
		"2026-12-24", // Christmas Eve
	},
	2027: {
		"2027-11-26", // Friday after Thanksgiving
	},
	2028: {
		"2028-07-03", // Day before Independence Day
		"2028-11-24", // Friday after Thanksgiving
	},
	2029: {
		"2029-07-03", // Day before Independence Day
		"2029-11-23", // Friday after Thanksgiving
		"2029-12-24", // Christmas Eve
	},
}

// Provider is a calendar.Provider over the published calendars.
type Provider struct{}

// Compile-time proof that the fake satisfies the provider interface.
var _ calendar.Provider = Provider{}

// New returns a calendar.Provider over the published NYSE calendars.
func New() calendar.Provider { return Provider{} }

// TradingDay reports whether the NYSE held a session on the date.
//
// It panics when the date's year is not covered by the published
// calendars, which is what a test wants: an uncovered date should
// stop the test, not answer a guess.
func TradingDay(date time.Time) bool {
	trading, err := Provider{}.TradingDay(date)
	if err != nil {
		panic(err)
	}
	return trading
}

// EarlyClose reports whether the session on the date was shortened.
func EarlyClose(date time.Time) bool {
	early, err := Provider{}.EarlyClose(date)
	if err != nil {
		panic(err)
	}
	return early
}

// TradingDay reports whether the NYSE held a session on the date.
func (p Provider) TradingDay(date time.Time) (bool, error) {
	if err := p.covered(date); err != nil {
		return false, err
	}
	if isWeekend(date) {
		return false, nil
	}
	return !contains(holidays[date.Year()], date.Format("2006-01-02")), nil
}

// EarlyClose reports whether the session on the date was shortened.
func (p Provider) EarlyClose(date time.Time) (bool, error) {
	if err := p.covered(date); err != nil {
		return false, err
	}
	return contains(earlyCloses[date.Year()], date.Format("2006-01-02")), nil
}

// SessionOpen returns the open of the session on the date.
func (p Provider) SessionOpen(date time.Time) (time.Time, error) {
	trading, err := p.TradingDay(date)
	if err != nil {
		return time.Time{}, err
	}
	if !trading {
		return time.Time{}, fmt.Errorf("%w: %s", calendar.ErrNoSession, date.Format("2006-01-02"))
	}
	return sessionTime(date, openHour, openMinute), nil
}

// SessionClose returns the close of the session on the date.
func (p Provider) SessionClose(date time.Time) (time.Time, error) {
	trading, err := p.TradingDay(date)
	if err != nil {
		return time.Time{}, err
	}
	if !trading {
		return time.Time{}, fmt.Errorf("%w: %s", calendar.ErrNoSession, date.Format("2006-01-02"))
	}
	early, err := p.EarlyClose(date)
	if err != nil {
		return time.Time{}, err
	}
	if early {
		return sessionTime(date, earlyCloseHour, earlyCloseMinute), nil
	}
	return sessionTime(date, closeHour, closeMinute), nil
}

// covered reports whether the provider has a published calendar for the
// date's year.
func (p Provider) covered(date time.Time) error {
	if _, ok := holidays[date.Year()]; ok {
		return nil
	}
	return fmt.Errorf("published: no published NYSE calendar for %d", date.Year())
}

// sessionTime returns the given wall-clock time on the date, in ET.
func sessionTime(date time.Time, hour, minute int) time.Time {
	y, m, d := date.Date()
	return time.Date(y, m, d, hour, minute, 0, 0, calendar.NYSE)
}

// isWeekend reports whether the date falls on a Saturday or Sunday.
func isWeekend(d time.Time) bool {
	wd := d.Weekday()
	return wd == time.Saturday || wd == time.Sunday
}

// contains reports whether the list holds the given date.
func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
