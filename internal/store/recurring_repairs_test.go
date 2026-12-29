package store_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rknightion/finstore/internal/store"
)

// A standing order evidence series is left out of agent.upcoming_payments only where a live row of
// agent.standing_orders covers its account; without one it is projected like any other series.
func TestUpcomingStandingOrderSeriesCoverage(t *testing.T) {
	r := newRecFix(t)
	cur, sav := r.acct["cur"], r.acct["sav"]
	r.standingOrder("covered", &cur, 5, 1000, false)
	r.standingOrder("withdrawn", &sav, 6, 6000, true)
	soSeries := func(name, acct, id string) {
		r.put(rs{name: name, acct: acct, amts: flat(2500, 4), offs: steps(4, 30, -20), detail: md("series_id", id)})
	}
	soSeries("Covered Co", "cur", "so_covered")
	soSeries("Orphan Co", "sav", "so_orphan")

	rows, err := r.q.Query(context.Background(), `SELECT payee_name, source FROM agent.upcoming_payments
		WHERE payee_name IN ('Covered Co', 'Orphan Co') ORDER BY payee_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var name, source string
		if err := rows.Scan(&name, &source); err != nil {
			t.Fatal(err)
		}
		if source != "standing_order" {
			t.Errorf("%s source = %s, want standing_order", name, source)
		}
		got[name]++
	}
	if got["Covered Co"] != 0 {
		t.Errorf("Covered Co has %d upcoming rows, want none (a live standing order covers its account)", got["Covered Co"])
	}
	if got["Orphan Co"] != 2 {
		t.Errorf("Orphan Co has %d upcoming rows, want 2 (no live standing order on its account)", got["Orphan Co"])
	}
}

// CashFlow reads agent.upcoming_payments. Only an order shown on the series' account
// replaces the projection. The quarterly series has just one payment in the window.
func TestCashFlowStandingOrderWindow(t *testing.T) {
	for _, tc := range []struct {
		name, account string
		next          int
		gone          bool
		wantAmounts   []int64
	}{
		{"stale", "cur", -1, false, []int64{2500}},
		{"today", "cur", 0, false, []int64{1000}},
		{"disappeared", "cur", 5, true, []int64{2500}},
		{"other account", "sav", 5, false, []int64{1000, 2500}},
		{"last day", "cur", 45, false, []int64{1000}},
		{"beyond horizon", "cur", 46, false, []int64{2500}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecFix(t)
			r.put(rs{name: "Quarter Co", acct: "cur", amts: flat(2500, 4), offs: steps(4, 90, -80), detail: md("series_id", "so_quarter")})
			acct := r.acct[tc.account]
			r.standingOrder("quarter", &acct, tc.next, 1000, tc.gone)

			cf, truncated, err := r.reader().CashFlow(t.Context(), store.CashFlowParams{})
			if err != nil || truncated {
				t.Fatalf("CashFlow: %v, truncated = %t", err, truncated)
			}
			var amounts []int64
			for _, p := range cf.Upcoming {
				if p.AmountMinor == nil {
					t.Fatalf("unexpected nil amount_minor on %+v", p)
				}
				amounts = append(amounts, *p.AmountMinor)
			}
			if !slices.Equal(amounts, tc.wantAmounts) {
				t.Errorf("upcoming amounts = %v, want %v", amounts, tc.wantAmounts)
			}
		})
	}
}

func TestCashFlowStandingOrderStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status *string
		want   string
	}{
		{"inactive", new("iNaCtIvE"), "Quarter Co"},
		{"active", new("Active"), "Scheduled Co"},
		{"unspecified", nil, "Scheduled Co"},
		{"unknown", new("Unrecognised"), "Scheduled Co"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecFix(t)
			r.put(rs{name: "Quarter Co", amts: flat(2500, 4), offs: steps(4, 90, -80), detail: md("series_id", "so_quarter")})
			s := store.StandingOrder{
				ID: uuid.NewSHA1(testNS, []byte("so/scheduled")), Source: "truelayer:ob-test",
				AccountID: new(r.acct["cur"].ID), BankRef: *r.acct["cur"].BankRef,
				MandateKey: "scheduled", Payee: new("Scheduled Co"), Status: tc.status,
				NextDate: new(r.date(5)), NextAmountMinor: new(int64(-1000)), Currency: new("GBP"),
			}
			if _, err := r.core.ApplyStandingOrder(t.Context(), s, []byte(`{}`), []byte("scheduled"), time.Now().UTC(), 20); err != nil {
				t.Fatal(err)
			}

			cf, truncated, err := r.reader().CashFlow(t.Context(), store.CashFlowParams{})
			if err != nil || truncated {
				t.Fatalf("CashFlow: %v, truncated = %t", err, truncated)
			}
			var payees []string
			for _, p := range cf.Upcoming {
				payees = append(payees, p.PayeeName)
			}
			if !slices.Equal(payees, []string{tc.want}) {
				t.Errorf("upcoming payees = %v, want [%s]", payees, tc.want)
			}
		})
	}
}

// Overdue series do not list past projected steps: only the first row may be before today.
func TestUpcomingOverdueSeriesSkipsMissedSteps(t *testing.T) {
	r := newRecFix(t)
	// Gaps of 8 days are weekly, but the projection steps 7: next expected today - 8 (overdue), and
	// the step after it, today - 1, is already past.
	r.put(rs{name: "Late Weekly Co", amts: flat(500, 5), offs: steps(5, 8, -16)})
	rows, err := r.q.Query(context.Background(), `SELECT date FROM agent.upcoming_payments WHERE payee_name = 'Late Weekly Co' ORDER BY date`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var d time.Time
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		got = append(got, d.Format("2006-01-02"))
	}
	want := []string{r.at(-8), r.at(6), r.at(13), r.at(20), r.at(27), r.at(34), r.at(41)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Late Weekly Co dates = %v, want %v", got, want)
	}
}

// The twelve month window of amount_kind includes the day exactly a year before the last payment.
func TestRecurringAmountKindWindowIsInclusive(t *testing.T) {
	r := newRecFix(t)
	r.put(rs{name: "Annual Co", amts: []int64{1000, 1200}, offs: []int{-370, -5}})
	x := one(t, r.recurring(), "Annual Co")
	if x.cadence != "yearly" || x.kind != "variable" {
		t.Errorf("Annual Co = cadence %s kind %s, want yearly variable (the price changed on the boundary day)", x.cadence, x.kind)
	}
}

// Ended-account standing orders are left out of agent.upcoming_payments (and do not suppress live
// multi-account series projections), while standing orders with a null next_amount_minor stay listed
// with a null amount rather than zero.
func TestUpcomingStandingOrderEndedAndNullAmount(t *testing.T) {
	r := newRecFix(t)
	ctx := t.Context()

	retired := testAccount("retired", "current", "api")
	retired.Source, retired.SourceKey = "truelayer", "tl_retired"
	retired.BankRef = new("309999 77777777")
	retired.EndedOn = new(r.date(-1))
	if err := r.core.UpsertAccount(ctx, retired); err != nil {
		t.Fatal(err)
	}
	r.acct["retired"] = retired

	// A multi-account standing_order series whose earlier charges were on the ended account and whose
	// latest charge is on the active account must still project because the ended-account order is hidden.
	for i, off := range steps(4, 30, -10) {
		acct := "retired"
		if i == 3 {
			acct = "sav"
		}
		r.tx(itx{acct: acct, key: "Retired Series/" + string(rune('a'+i)), date: r.at(off), amt: -2200,
			desc: "Retired Series", detail: md("series_id", "so_retired")})
	}

	addOrder := func(key string, acct *store.Account, payee string, nextOff int, nextAmt *int64) {
		t.Helper()
		s := store.StandingOrder{
			ID: uuid.NewSHA1(testNS, []byte("so/"+key)), BankRef: "309999 " + key, Source: "truelayer:ob-test",
			MandateKey: key, Payee: new(payee), Reference: new("MADE UP REF"), Frequency: new("MONTHLY"),
			Status: new("ACTIVE"), FirstDate: new(r.date(-100)), FirstAmountMinor: new(int64(-1000)),
			NextDate: new(r.date(nextOff)), NextAmountMinor: nextAmt, Currency: new("GBP"),
		}
		if acct != nil {
			s.AccountID = &acct.ID
		}
		if _, err := r.core.ApplyStandingOrder(ctx, s, []byte(`{"payee":"`+payee+`"}`), []byte(key), time.Now().UTC(), 20); err != nil {
			t.Fatal(err)
		}
	}
	cur := r.acct["cur"]
	addOrder("ended", &retired, "Ghost Landlord", 5, new(int64(-120000)))
	addOrder("nullamt", &cur, "Variable Club", 7, nil)
	addOrder("unlinked", nil, "Unresolved Order", 9, new(int64(-3300)))

	type viewRow struct {
		name   string
		amt    *int64
		source string
		slug   *string
	}
	rows, err := r.q.Query(ctx, `SELECT payee_name, amount_minor, source, account_slug FROM agent.upcoming_payments ORDER BY date, payee_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	byName := map[string][]viewRow{}
	for rows.Next() {
		var row viewRow
		if err := rows.Scan(&row.name, &row.amt, &row.source, &row.slug); err != nil {
			t.Fatal(err)
		}
		byName[row.name] = append(byName[row.name], row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := byName["Ghost Landlord"]; len(got) != 0 {
		t.Errorf("agent.upcoming_payments leaked ended-account standing order: %+v", got)
	}
	if got := byName["Retired Series"]; len(got) == 0 {
		t.Errorf("ended-account standing order suppressed live multi-account series projection")
	}
	if got := byName["Variable Club"]; len(got) != 1 || got[0].amt != nil || got[0].source != "standing_order" {
		t.Errorf("Variable Club in view = %+v, want 1 standing_order row with nil amount", got)
	}
	if got := byName["Unresolved Order"]; len(got) != 1 || got[0].amt == nil || *got[0].amt != 3300 || got[0].slug != nil {
		t.Errorf("Unresolved Order in view = %+v, want 1 row with 3300 and nil account_slug", got)
	}

	cf, truncated, err := r.reader().CashFlow(ctx, store.CashFlowParams{})
	if err != nil || truncated {
		t.Fatalf("CashFlow: %v, truncated = %t", err, truncated)
	}
	raw, err := json.Marshal(cf.Upcoming)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []struct {
		PayeeName   string  `json:"payee_name"`
		AmountMinor *int64  `json:"amount_minor"`
		Source      string  `json:"source"`
		AccountSlug *string `json:"account_slug"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, u := range decoded {
		seen[u.PayeeName]++
		if u.PayeeName == "Variable Club" && u.AmountMinor != nil {
			t.Errorf("CashFlow Variable Club amount_minor = %d, want null", *u.AmountMinor)
		}
		if u.PayeeName == "Unresolved Order" && (u.AmountMinor == nil || *u.AmountMinor != 3300 || u.AccountSlug != nil) {
			t.Errorf("CashFlow Unresolved Order = %+v, want 3300 and nil account_slug", u)
		}
	}
	if seen["Ghost Landlord"] != 0 {
		t.Errorf("CashFlow leaked ended-account standing order Ghost Landlord")
	}
	if seen["Retired Series"] == 0 {
		t.Errorf("CashFlow suppressed live multi-account series Retired Series")
	}
	if seen["Variable Club"] != 1 {
		t.Errorf("CashFlow Variable Club count = %d, want 1", seen["Variable Club"])
	}
}
