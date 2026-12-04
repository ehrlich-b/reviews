package offday

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	got, err := Parse(" 2026-12-25,2026-12-24 ,,2026-12-25")
	if err != nil || strings.Join(got, ",") != "2026-12-24,2026-12-25" {
		t.Fatalf("Parse = %v, %v", got, err)
	}
	if got, err := Parse(""); err != nil || len(got) != 0 {
		t.Fatalf("empty = %v, %v", got, err)
	}
	for _, bad := range []string{"2026-12-32", "12/24/2026", "2026-2-1", "2026-12-24;2026-12-25", "tomorrow", "2026-12-24,x"} {
		if _, err := Parse(bad); err == nil {
			t.Fatalf("Parse(%q) accepted", bad)
		}
	}
}

func TestIsAndHolidaySince(t *testing.T) {
	Set([]string{"2026-11-26", "2026-11-27"})
	defer Set(nil)
	ny, _ := time.LoadLocation("America/New_York")
	for day, off := range map[int]bool{25: false, 26: true, 27: true, 28: true, 29: true, 30: false} {
		if Is(time.Date(2026, 11, day, 12, 0, 0, 0, ny)) != off {
			t.Fatalf("11/%d off = %v", day, !off)
		}
	}
	// The weekday after Wednesday 11/25 is Thursday's holiday (from Thursday on); Tuesday's is Wednesday, a working
	// day; Friday 11/20's is Monday 11/23.
	if !HolidayNext("2026-11-25") || HolidayNext("2026-11-24") || HolidayNext("2026-11-20") || !HolidayNext("2026-11-26") {
		t.Fatal("HolidayNext")
	}
	// A Friday before a Monday holiday: the weekend is skipped, Monday is the holiday.
	Set([]string{"2026-11-23"})
	if !HolidayNext("2026-11-20") {
		t.Fatal("HolidayNext over a weekend")
	}
	Set([]string{"2026-11-26", "2026-11-27"})
	if strings.Join(Holidays(), ",") != "2026-11-26,2026-11-27" {
		t.Fatalf("Holidays = %v", Holidays())
	}
}
