package published_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/marcuspeh/trading-framework/calendar/published"
)

// date parses a YYYY-MM-DD string.
func date(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return d
}

// The published NYSE holiday calendars.
//
// Source: the NYSE Group holiday calendar, as served by the
// market-data-service.
var publishedHolidays = map[int][]string{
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

// The published NYSE early-close calendars.
//
// Source: the NYSE Group holiday and early closings calendar.
var publishedEarlyCloses = map[int][]string{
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

// The provider's holidays are exactly the published calendar's, and no
// other day is closed.
func TestProvider_HolidaysMatchThePublishedCalendar(t *testing.T) {
	p := published.New()
	for year, published := range publishedHolidays {
		for _, s := range published {
			d := date(t, s)
			trading, err := p.TradingDay(d)
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			if trading {
				t.Errorf("%s should be closed", s)
			}
		}

		// No other weekday in the year is closed.
		for d := date(t, yearStart(year)); d.Year() == year; d = d.AddDate(0, 0, 1) {
			if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
				continue
			}
			if contains(published, d.Format("2006-01-02")) {
				continue
			}
			trading, err := p.TradingDay(d)
			if err != nil {
				t.Fatalf("%s: %v", d.Format("2006-01-02"), err)
			}
			if !trading {
				t.Errorf("unexpected closure on %s", d.Format("2006-01-02"))
			}
		}
	}
}

// The provider's early closes are exactly the published calendar's, and
// no other day closes early.
func TestProvider_EarlyClosesMatchThePublishedCalendar(t *testing.T) {
	p := published.New()
	for year, published := range publishedEarlyCloses {
		for _, s := range published {
			early, err := p.EarlyClose(date(t, s))
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			if !early {
				t.Errorf("%s should close early", s)
			}
		}

		// No other weekday in the year closes early.
		for d := date(t, yearStart(year)); d.Year() == year; d = d.AddDate(0, 0, 1) {
			if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
				continue
			}
			if contains(published, d.Format("2006-01-02")) {
				continue
			}
			early, err := p.EarlyClose(d)
			if err != nil {
				t.Fatalf("%s: %v", d.Format("2006-01-02"), err)
			}
			if early {
				t.Errorf("unexpected early close on %s", d.Format("2006-01-02"))
			}
		}
	}
}

// The NYSE closed on January 9th 2025 for the National Day of Mourning
// for President Carter. A rule-based calendar cannot know that: the day
// is an ordinary Thursday. The published calendar can, and the provider
// serves it.
func TestProvider_ClosesForTheNationalDayOfMourning(t *testing.T) {
	trading, err := published.New().TradingDay(date(t, "2025-01-09"))
	if err != nil {
		t.Fatal(err)
	}
	if trading {
		t.Fatal("2025-01-09 should be closed for the National Day of Mourning")
	}
}

// New Year's Day 2028 falls on a Saturday, and the NYSE observes no
// replacement holiday: Friday December 31st 2027 is an ordinary
// trading day.
//
// A rule-based calendar that assumes the federal weekend rule would
// close it. This is the case that distinguishes the published calendar
// from the rules, so it is pinned here.
func TestProvider_DoesNotCloseForNewYearOnASaturday(t *testing.T) {
	p := published.New()

	trading, err := p.TradingDay(date(t, "2027-12-31"))
	if err != nil {
		t.Fatal(err)
	}
	if !trading {
		t.Fatal("2027-12-31 should be a trading day: no New Year holiday is observed for it")
	}

	early, err := p.EarlyClose(date(t, "2027-12-31"))
	if err != nil {
		t.Fatal(err)
	}
	if early {
		t.Fatal("2027-12-31 should be a full session, not an early close")
	}
}

// A year the published calendars do not cover is an error rather than a
// guess.
func TestProvider_RefusesAnUncoveredYear(t *testing.T) {
	for _, s := range []string{"2004-12-31", "2030-01-02"} {
		if _, err := published.New().TradingDay(date(t, s)); err == nil {
			t.Fatalf("%s: expected an error for a year with no published calendar", s)
		}
	}
}

// The session times are only defined for a day the exchange traded on.
func TestProvider_SessionTimesOnANonSessionDay(t *testing.T) {
	p := published.New()

	if _, err := p.SessionClose(date(t, "2024-01-06")); err == nil {
		t.Fatal("expected an error for the close of a day with no session")
	}
	if _, err := p.SessionOpen(date(t, "2024-01-06")); err == nil {
		t.Fatal("expected an error for the open of a day with no session")
	}
}

// The session open and close are the published times.
func TestProvider_SessionTimes(t *testing.T) {
	p := published.New()

	open, err := p.SessionOpen(date(t, "2024-01-03"))
	if err != nil {
		t.Fatal(err)
	}
	if open.Hour() != 9 || open.Minute() != 30 {
		t.Errorf("open = %v want 09:30", open)
	}

	close, err := p.SessionClose(date(t, "2024-01-03"))
	if err != nil {
		t.Fatal(err)
	}
	if close.Hour() != 16 || close.Minute() != 0 {
		t.Errorf("close = %v want 16:00", close)
	}

	// An early-close day closes at 13:00.
	close, err = p.SessionClose(date(t, "2024-11-29"))
	if err != nil {
		t.Fatal(err)
	}
	if close.Hour() != 13 || close.Minute() != 0 {
		t.Errorf("close = %v want 13:00 on an early-close day", close)
	}
}

// yearStart returns the first day of the year in YYYY-MM-DD form.
func yearStart(year int) string {
	return fmt.Sprintf("%04d-01-01", year)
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
