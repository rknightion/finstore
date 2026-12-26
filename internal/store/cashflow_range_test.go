package store

import (
	"errors"
	"testing"
	"time"
)

func TestCashFlowRange(t *testing.T) {
	dec26 := time.Date(2026, time.December, 26, 12, 0, 0, 0, time.UTC)
	jan1 := time.Date(2026, time.January, 1, 0, 5, 0, 0, time.UTC)
	// 2026-07-31 23:30 UTC is 2026-08-01 00:30 BST in Europe/London.
	bstRollover := time.Date(2026, time.July, 31, 23, 30, 0, 0, time.UTC)

	for _, tc := range []struct {
		name             string
		from, to         string
		now              time.Time
		wantFrom, wantTo string
		wantInvalid      bool
	}{
		{name: "defaults", now: dec26, wantFrom: "2025-12", wantTo: "2026-11"},
		{name: "defaults jan 1 rollover", now: jan1, wantFrom: "2025-01", wantTo: "2025-12"},
		{name: "defaults Europe/London BST rollover", now: bstRollover, wantFrom: "2025-08", wantTo: "2026-07"},
		{name: "to only", to: "2026-06", now: dec26, wantFrom: "2025-07", wantTo: "2026-06"},
		{name: "from before last complete month", from: "2026-09", now: dec26, wantFrom: "2026-09", wantTo: "2026-11"},
		{name: "from equals last complete month", from: "2026-11", now: dec26, wantFrom: "2026-11", wantTo: "2026-11"},
		{name: "from equals current month extends to_month", from: "2026-12", now: dec26, wantFrom: "2026-12", wantTo: "2026-12"},
		{name: "from equals current month across BST midnight", from: "2026-08", now: bstRollover, wantFrom: "2026-08", wantTo: "2026-08"},
		{name: "from in future without to_month rejected", from: "2027-01", now: dec26, wantInvalid: true},
		{name: "explicit future range allowed", from: "2030-03", to: "2030-03", now: dec26, wantFrom: "2030-03", wantTo: "2030-03"},
		{name: "from after explicit to rejected", from: "2026-03", to: "2026-02", now: dec26, wantInvalid: true},
		{name: "bad from format", from: "2026-13", now: dec26, wantInvalid: true},
		{name: "bad to format", to: "2026-01-01", now: dec26, wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotFrom, gotTo, err := cashFlowRange(tc.from, tc.to, tc.now)
			if tc.wantInvalid {
				if !errors.Is(err, ErrInvalid) || Outcome(err) != OutcomeInvalid {
					t.Fatalf("cashFlowRange(%q, %q) = (%q, %q, %v), want ErrInvalid", tc.from, tc.to, gotFrom, gotTo, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("cashFlowRange(%q, %q): %v", tc.from, tc.to, err)
			}
			if gotFrom != tc.wantFrom || gotTo != tc.wantTo {
				t.Errorf("cashFlowRange(%q, %q) = (%q, %q), want (%q, %q)", tc.from, tc.to, gotFrom, gotTo, tc.wantFrom, tc.wantTo)
			}
		})
	}
}
