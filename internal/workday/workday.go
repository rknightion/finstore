// Package workday says which days a bank in England and Wales works: every day but a Saturday, a
// Sunday or a bank holiday. The bank holidays are the ones set by rule (New Year's Day, Good Friday,
// Easter Monday, the early May, spring and summer bank holidays, Christmas Day and Boxing Day, each
// moved to the next free weekday when it falls at a weekend). A holiday proclaimed for one year
// only, or a rule-based one moved for one year, is not known here and counts as a working day.
package workday

import "time"

// Working reports whether the calendar day y-m-d is a working day.
func Working(y int, m time.Month, d int) bool {
	day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	if weekend(day) {
		return false
	}
	_, holiday := bankHolidays(day.Year())[day]
	return !holiday
}

// EndOfNextWorkingDay returns the instant the first working day after t's calendar day in loc
// ends: midnight in loc at the start of the day after it.
func EndOfNextWorkingDay(t time.Time, loc *time.Location) time.Time {
	local := t.In(loc)
	y, m, d := local.Date()
	for i := 1; ; i++ {
		next := time.Date(y, m, d+i, 0, 0, 0, 0, time.UTC)
		if Working(next.Year(), next.Month(), next.Day()) {
			return time.Date(next.Year(), next.Month(), next.Day()+1, 0, 0, 0, 0, loc)
		}
	}
}

func weekend(day time.Time) bool {
	return day.Weekday() == time.Saturday || day.Weekday() == time.Sunday
}

// bankHolidays returns the rule-based bank holidays of England and Wales in year y, as midnight
// UTC values.
func bankHolidays(y int) map[time.Time]struct{} {
	date := func(m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	out := map[time.Time]struct{}{}
	// substitute takes the first weekday on or after day that is not already a holiday.
	substitute := func(day time.Time) {
		for weekend(day) || has(out, day) {
			day = day.AddDate(0, 0, 1)
		}
		out[day] = struct{}{}
	}
	substitute(date(time.January, 1))
	easter := easterSunday(y)
	out[easter.AddDate(0, 0, -2)] = struct{}{}
	out[easter.AddDate(0, 0, 1)] = struct{}{}
	out[firstMonday(date(time.May, 1))] = struct{}{}
	out[lastMonday(date(time.May, 31))] = struct{}{}
	out[lastMonday(date(time.August, 31))] = struct{}{}
	substitute(date(time.December, 25))
	substitute(date(time.December, 26))
	return out
}

func has(set map[time.Time]struct{}, day time.Time) bool {
	_, ok := set[day]
	return ok
}

func firstMonday(from time.Time) time.Time {
	for from.Weekday() != time.Monday {
		from = from.AddDate(0, 0, 1)
	}
	return from
}

func lastMonday(from time.Time) time.Time {
	for from.Weekday() != time.Monday {
		from = from.AddDate(0, 0, -1)
	}
	return from
}

// easterSunday is the anonymous Gregorian computus.
func easterSunday(y int) time.Time {
	a := y % 19
	b, c := y/100, y%100
	d, e := b/4, b%4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i, k := c/4, c%4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := (h+l-7*m+114)%31 + 1
	return time.Date(y, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}
