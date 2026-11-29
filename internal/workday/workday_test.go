package workday

import (
	"slices"
	"testing"
	"time"
)

// govUK is the England and Wales list GOV.UK publishes (www.gov.uk/bank-holidays.json) for the
// years with no one-off or moved holiday; 2020, 2022 and 2023 each have one and are left out.
var govUK = []string{
	"2019-01-01",
	"2019-04-19",
	"2019-04-22",
	"2019-05-06",
	"2019-05-27",
	"2019-08-26",
	"2019-12-25",
	"2019-12-26",
	"2021-01-01",
	"2021-04-02",
	"2021-04-05",
	"2021-05-03",
	"2021-05-31",
	"2021-08-30",
	"2021-12-27",
	"2021-12-28",
	"2024-01-01",
	"2024-03-29",
	"2024-04-01",
	"2024-05-06",
	"2024-05-27",
	"2024-08-26",
	"2024-12-25",
	"2024-12-26",
	"2025-01-01",
	"2025-04-18",
	"2025-04-21",
	"2025-05-05",
	"2025-05-26",
	"2025-08-25",
	"2025-12-25",
	"2025-12-26",
	"2026-01-01",
	"2026-04-03",
	"2026-04-06",
	"2026-05-04",
	"2026-05-25",
	"2026-08-31",
	"2026-12-25",
	"2026-12-28",
	"2027-01-01",
	"2027-03-26",
	"2027-03-29",
	"2027-05-03",
	"2027-05-31",
	"2027-08-30",
	"2027-12-27",
	"2027-12-28",
	"2028-01-03",
	"2028-04-14",
	"2028-04-17",
	"2028-05-01",
	"2028-05-29",
	"2028-08-28",
	"2028-12-25",
	"2028-12-26",
}

func TestBankHolidaysMatchThePublishedList(t *testing.T) {
	years := []int{2019, 2021, 2024, 2025, 2026, 2027, 2028}
	var got []string
	for _, y := range years {
		for day := time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC); day.Year() == y; day = day.AddDate(0, 0, 1) {
			if !weekend(day) && !Working(day.Year(), day.Month(), day.Day()) {
				got = append(got, day.Format(time.DateOnly))
			}
		}
	}
	if !slices.Equal(got, govUK) {
		t.Errorf("bank holidays\n got %v\nwant %v", got, govUK)
	}
}

func TestWeekendsAreNotWorkingDays(t *testing.T) {
	if Working(2026, time.November, 28) || Working(2026, time.November, 29) {
		t.Error("a Saturday or Sunday is a working day")
	}
	if !Working(2026, time.November, 30) {
		t.Error("an ordinary Monday is not a working day")
	}
}

func TestEndOfNextWorkingDay(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, london) }
	for _, c := range []struct {
		name     string
		from     time.Time
		wantEnds time.Time
	}{
		{"Saturday morning waits for Monday", at(2026, 11, 28, 6, 20), at(2026, 12, 1, 0, 0)},
		{"Friday evening waits for Monday", at(2026, 11, 27, 18, 24), at(2026, 12, 1, 0, 0)},
		{"a weekday waits for the next day", at(2026, 11, 25, 6, 20), at(2026, 11, 27, 0, 0)},
		{"Christmas Eve skips Christmas, the weekend and the Boxing Day substitute", at(2026, 12, 24, 18, 0), at(2026, 12, 30, 0, 0)},
		{"Maundy Thursday skips Good Friday to Easter Monday", at(2027, 3, 25, 12, 0), at(2027, 3, 31, 0, 0)},
		// 23:30 UTC on a Friday in summer is already Saturday in London.
		{"the day is the one in loc", time.Date(2027, 7, 2, 23, 30, 0, 0, time.UTC), at(2027, 7, 6, 0, 0)},
	} {
		if got := EndOfNextWorkingDay(c.from, london); !got.Equal(c.wantEnds) {
			t.Errorf("%s: %v, want %v", c.name, got, c.wantEnds)
		}
	}
}
