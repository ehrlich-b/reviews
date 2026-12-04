package stats

import (
	"testing"

	"github.com/ehrlich-b/reviews/internal/offday"
)

// The SLA's business hours skip a company holiday like a weekend, by UTC date: Wednesday noon to
// Monday noon over Thanksgiving is 24 business hours, not 72.
func TestBusinessHoursSkipsHolidays(t *testing.T) {
	from, to := ts("2026-11-25T12:00:00Z"), ts("2026-11-30T12:00:00Z")
	if h := BusinessHours(from, to, 0, 0); h != 72 {
		t.Fatalf("no holidays: %v, want 72", h)
	}
	offday.Set([]string{"2026-11-26", "2026-11-27"})
	defer offday.Set(nil)
	if h := BusinessHours(from, to, 0, 0); h != 24 {
		t.Fatalf("over Thanksgiving: %v, want 24", h)
	}
}
