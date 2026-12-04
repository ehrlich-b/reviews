package server

import (
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/offday"
)

// /nag shows the configured holidays and, on one, that no DMs go out today.
func TestNagPageShowsHolidays(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	if _, html := nagPageAt(t, s, tuesday2pm); !strings.Contains(html, "holidays</span>") || !strings.Contains(html, "none set") {
		t.Fatal("no holidays chip with none set")
	}
	offday.Set([]string{"2026-12-24", "2026-12-25"})
	defer offday.Set(nil)
	d, html := nagPageAt(t, s, tuesday2pm)
	if d.HolidayToday != "" || !strings.Contains(html, "2026-12-24, 2026-12-25") || strings.Contains(html, "no DMs go out today") {
		t.Fatalf("a working day: %q", d.HolidayToday)
	}
	ny, _ := time.LoadLocation("America/New_York")
	_, html = nagPageAt(t, s, time.Date(2026, 12, 24, 14, 0, 0, 0, ny))
	if !strings.Contains(html, "today (Thu 2026-12-24) is a company holiday: no DMs go out today") {
		t.Fatal("Christmas Eve: no holiday notice")
	}
}
