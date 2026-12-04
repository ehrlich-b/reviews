// Package offday is the company's days off: Saturdays, Sundays and the company holidays in NAG_HOLIDAYS. A holiday is treated
// exactly like a Saturday, by the date in whatever zone the caller's time is in (each person's local date for the
// nag, UTC for the SLA numbers). The dates are company-wide (US); a later calendar feed can supply them through Set.
package offday

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

var holidays atomic.Pointer[map[string]bool]

// Parse reads NAG_HOLIDAYS: a comma list of YYYY-MM-DD dates, spaces allowed, duplicates dropped. Empty is none.
// Any malformed date is an error: the service refuses to start rather than run without a holiday it was given.
func Parse(s string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		d, err := time.Parse("2006-01-02", f)
		if err != nil || d.Format("2006-01-02") != f {
			return nil, fmt.Errorf("NAG_HOLIDAYS: %q is not a YYYY-MM-DD date", f)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Set replaces the holiday list (dates as Parse returns them). nil or empty: no holidays.
func Set(days []string) {
	m := make(map[string]bool, len(days))
	for _, d := range days {
		m[d] = true
	}
	holidays.Store(&m)
}

// Holidays is the configured list, oldest first.
func Holidays() []string {
	m := holidays.Load()
	if m == nil {
		return nil
	}
	out := make([]string, 0, len(*m))
	for d := range *m {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// IsHoliday is whether t's date, in t's own zone, is a company holiday.
func IsHoliday(t time.Time) bool { return isHolidayDay(t.Format("2006-01-02")) }

func isHolidayDay(day string) bool {
	m := holidays.Load()
	return m != nil && (*m)[day]
}

// Is is whether t's date, in t's own zone, is a day off: a Saturday, a Sunday or a company holiday. Every place the
// nag or the SLA numbers treated a weekend as special asks this instead.
func Is(t time.Time) bool {
	return t.Weekday() == time.Saturday || t.Weekday() == time.Sunday || IsHoliday(t)
}

// HolidayNext is whether the first weekday after the day after (YYYY-MM-DD, a person's local date) is a company
// holiday. That weekday is the digest that would turn after's listing into a miss; a holiday is never a digest day, so
// it never does. Callers ask only about a listing day that is over, so a holiday still ahead (a Friday
// listing on the weekend before a Monday holiday) forgives it too.
func HolidayNext(after string) bool {
	d, err := time.Parse("2006-01-02", after)
	if err != nil {
		return false
	}
	for d = d.AddDate(0, 0, 1); d.Weekday() == time.Saturday || d.Weekday() == time.Sunday; d = d.AddDate(0, 0, 1) {
	}
	return isHolidayDay(d.Format("2006-01-02"))
}
