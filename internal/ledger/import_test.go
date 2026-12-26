package ledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rknightion/finstore/internal/importer/importertest"
	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/telemetry/telemetrytest"
)

// Three consecutive made-up months as manual-csv. A manual-csv statement covers its first to its
// last row date: September 3 to 28 (closing 97.00), October 5 (96.00), November 10 (95.50).
var (
	sepCSV = csvFile(10000, csvRow{"2030-09-03", "DEB", -500, "MADE UP"}, csvRow{"2030-09-28", "BGC", 200, "MADE UP"})
	octCSV = csvFile(9700, csvRow{"2030-10-05", "DEB", -100, "MADE UP"})
	novCSV = csvFile(9600, csvRow{"2030-11-10", "DEB", -50, "MADE UP"})
)

// halifaxRows is two made-up rows in month of 2030 that add 100.00 to the balance.
func halifaxRows(month time.Month) []importertest.Row {
	day := func(d int) string { return time.Date(2030, month, d, 0, 0, 0, 0, time.UTC).Format("02 Jan 06") }
	return []importertest.Row{
		{Date: day(3), Desc: "MADE UP PAYROLL", Type: "FPI", In: 12000},
		{Date: day(20), Desc: "MADE UP SHOP", Type: "DEB", Out: 2000},
	}
}

// halifaxPDF is a generated Halifax statement for the whole of month in 2030.
func halifaxPDF(month time.Month, opening int64, rows []importertest.Row, sortCode, account string) []byte {
	g := importertest.New(opening, rows)
	g.Start = time.Date(2030, month, 1, 0, 0, 0, 0, time.UTC)
	g.End = g.Start.AddDate(0, 1, -1)
	g.SortCode, g.Account = sortCode, account
	return g.PDF()
}

func monthEnd(month time.Month) time.Time {
	return time.Date(2030, month+1, 0, 0, 0, 0, 0, time.UTC)
}

// coverageState is the account's reconciliation_state in agent.coverage.
func (e *env) coverageState(slug string) string {
	e.t.Helper()
	var s string
	if err := e.app.DB().QueryRow(context.Background(),
		"SELECT reconciliation_state FROM agent.coverage WHERE account_slug = $1", slug).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) gaps(account string) []store.FileGap {
	e.t.Helper()
	g, err := e.core().ListFileGaps(context.Background(), wantAccountID(ledger.SourceManual, account))
	if err != nil {
		e.t.Fatal(err)
	}
	return g
}

func (e *env) addFileAccount(slug string) {
	e.operator(ledger.EntryAccountAdd, ledger.AccountAdd{Slug: slug, Type: "current", Currency: "GBP"})
}

// (a)
func TestEarlierStatementImportedAfterTheLaterOneJoinsWithoutAGap(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addFileAccount("halifax-current")
	// October closes at 500.00 + 100.00; November opens there.
	e.importFile("halifax-current", "halifax-pdf", halifaxPDF(time.November, 60000, halifaxRows(time.November), "11-22-33", "12345678"))
	e.catchUp()
	e.importFile("halifax-current", "halifax-pdf", halifaxPDF(time.October, 50000, halifaxRows(time.October), "11-22-33", "12345678"))
	if st := e.catchUp(); st.FilesRejected != 0 || st.TransactionsCreated != 2 {
		t.Fatalf("stats %+v", st)
	}
	if g := e.gaps("halifax-current"); len(g) != 0 {
		t.Fatalf("gaps %+v", g)
	}
	r := e.recon(wantAccountID(ledger.SourceManual, "halifax-current"))
	if r.BreakCount != 0 || !sameDay(r.ReconciledThrough, monthEnd(time.November)) || r.LastCheckOK == nil || !*r.LastCheckOK {
		t.Fatalf("reconciliation %+v", r)
	}
	if s := e.coverageState("halifax-current"); s != "reconciled" {
		t.Fatalf("coverage state %q", s)
	}
}

// (b)
func TestMissingMiddleStatementIsAGapUntilItArrivesInEitherOrder(t *testing.T) {
	t.Parallel()
	for name, order := range map[string][][]byte{"september first": {sepCSV, novCSV}, "november first": {novCSV, sepCSV}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.addFileAccount("bank-current")
			for _, f := range order {
				e.importFile("bank-current", "manual-csv", f)
				e.catchUp()
			}
			g := e.gaps("bank-current")
			if len(g) != 1 || !g[0].AfterDate.Equal(date("2030-09-28")) || !g[0].BeforeDate.Equal(date("2030-11-10")) ||
				g[0].DiffMinor != 9600-9700 {
				t.Fatalf("gaps %+v", g)
			}
			accID := wantAccountID(ledger.SourceManual, "bank-current")
			if r := e.recon(accID); r.BreakCount != 1 || !sameDay(r.ReconciledThrough, date("2030-09-28")) ||
				r.LastCheckOK == nil || *r.LastCheckOK || r.LastDiffMinor == nil || *r.LastDiffMinor != 9600-9700 {
				t.Fatalf("with the gap: %+v", r)
			}
			if s := e.coverageState("bank-current"); s != "mismatch" {
				t.Fatalf("coverage state %q with a gap", s)
			}

			e.importFile("bank-current", "manual-csv", octCSV)
			e.catchUp()
			if g := e.gaps("bank-current"); len(g) != 0 {
				t.Fatalf("October did not close the gap: %+v", g)
			}
			if r := e.recon(accID); r.BreakCount != 0 || !sameDay(r.ReconciledThrough, date("2030-11-10")) || !*r.LastCheckOK {
				t.Fatalf("after the heal: %+v", r)
			}
			if s := e.coverageState("bank-current"); s != "reconciled" {
				t.Fatalf("coverage state %q after the heal", s)
			}
		})
	}
}

// (c)
func TestPartAndFullStatementInEitherOrderLeaveNoGapOrDuplicates(t *testing.T) {
	t.Parallel()
	rows := halifaxRows(time.January)
	rows = append(rows, importertest.Row{Date: "28 Jan 30", Desc: "MADE UP BILL", Type: "DD", Out: 500})
	partPDF := func() []byte {
		g := importertest.New(40000, rows[:2])
		g.Start, g.End = date("2030-01-01"), date("2030-01-20")
		g.SortCode, g.Account = "11-22-33", "12345678"
		return g.PDF()
	}()
	fullPDF := halifaxPDF(time.January, 40000, rows, "11-22-33", "12345678")
	csvRows := []csvRow{{"2030-01-03", "DEB", -1250, "MADE UP"}, {"2030-01-05", "DEB", -1250, "MADE UP"}, {"2030-01-20", "BGC", 100000, "MADE UP"}}
	partCSV, fullCSV := csvFile(50000, csvRows[:2]...), csvFile(50000, csvRows...)

	cases := []struct {
		name, format string
		files        [][]byte
		through      time.Time
	}{
		{"pdf part then full", "halifax-pdf", [][]byte{partPDF, fullPDF}, date("2030-01-31")},
		{"pdf full then part", "halifax-pdf", [][]byte{fullPDF, partPDF}, date("2030-01-31")},
		{"csv part then full", "manual-csv", [][]byte{partCSV, fullCSV}, date("2030-01-20")},
		{"csv full then part", "manual-csv", [][]byte{fullCSV, partCSV}, date("2030-01-20")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.addFileAccount("bank-current")
			for _, f := range c.files {
				e.importFile("bank-current", c.format, f)
				e.catchUp()
			}
			accID := wantAccountID(ledger.SourceManual, "bank-current")
			if n := e.countTxns(accID); n != 3 {
				t.Fatalf("%d transactions, want 3", n)
			}
			if g := e.gaps("bank-current"); len(g) != 0 {
				t.Fatalf("gaps %+v", g)
			}
			if r := e.recon(accID); r.BreakCount != 0 || !sameDay(r.ReconciledThrough, c.through) {
				t.Fatalf("reconciliation %+v", r)
			}
		})
	}
}

func TestStatementForAnotherBankAccountIsRejectedLiveAndOnReplay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.addFileAccount("halifax-current")
	e.importFile("halifax-current", "halifax-pdf", halifaxPDF(time.January, 40000, halifaxRows(time.January), "11-22-33", "1234 5678"))
	e.catchUp()
	accID := wantAccountID(ledger.SourceManual, "halifax-current")
	if a := e.account("halifax-current"); a.BankRef == nil || *a.BankRef != "112233 12345678" {
		t.Fatalf("bank_ref %v, want the first statement's", a.BankRef)
	}

	e.importFile("halifax-current", "halifax-pdf", halifaxPDF(time.February, 50000, halifaxRows(time.February), "11-22-33", "87654321"))
	if st := e.catchUp(); st.FilesRejected != 1 || st.TransactionsCreated != 0 || len(st.Rejections) != 1 || st.Rejections[0] != "account_mismatch" {
		t.Fatalf("stats %+v", st)
	}
	if n := e.countTxns(accID); n != 2 {
		t.Fatalf("%d transactions, want only January's 2", n)
	}
	stmts, err := e.core().ListStatements(ctx, accID)
	if err != nil || len(stmts) != 1 {
		t.Fatalf("statements %+v, %v", stmts, err)
	}
	if a := e.account("halifax-current"); *a.BankRef != "112233 12345678" {
		t.Fatalf("a rejected statement changed bank_ref to %s", *a.BankRef)
	}
	logged := e.logs.String()
	if !strings.Contains(logged, "account_mismatch") {
		t.Fatalf("rejection log: %s", logged)
	}
	telemetrytest.AssertNoCanaryLeaks(t, telemetrytest.CheckLogOutput(logged, []string{"87654321", "12345678"}))

	if diffs := e.renormalise(true); len(diffs) != 0 {
		t.Fatalf("rebuild differs: %+v", diffs)
	}
	e.renormalise(false)
	if a := e.account("halifax-current"); a.BankRef == nil || *a.BankRef != "112233 12345678" {
		t.Fatalf("bank_ref after rebuild %v", a.BankRef)
	}
	if n := e.countTxns(accID); n != 2 {
		t.Fatalf("%d transactions after rebuild, want 2", n)
	}
}

func TestStatementFailingItsOwnCheckStoresNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.addFileAccount("bank-current")
	bad := []byte("date,type,amount,balance_after,description\n2030-01-03,DEB,-5.00,95.00,MADE UP\n2030-01-04,DEB,-5.00,91.00,MADE UP\n")
	e.importFile("bank-current", "manual-csv", bad)
	st := e.catchUp()
	if st.FilesRejected != 1 || st.TransactionsCreated != 0 {
		t.Fatalf("stats %+v", st)
	}
	accID := wantAccountID(ledger.SourceManual, "bank-current")
	if n := e.countTxns(accID); n != 0 {
		t.Fatalf("%d rows stored from a rejected file", n)
	}
	if _, err := e.core().LatestBalanceSnapshot(ctx, accID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a rejected file stored a balance: %v", err)
	}
	if stmts, _ := e.core().ListStatements(ctx, accID); len(stmts) != 0 {
		t.Fatalf("a rejected file stored a statement: %+v", stmts)
	}
	if r := e.recon(accID); r.ReconciledThrough != nil || r.LastCheckAt != nil {
		t.Fatalf("a rejected file changed reconciliation: %+v", r)
	}
	if e.lastSeq() != e.maxRawSeq() {
		t.Fatal("last_seq did not advance past the rejected file")
	}
}

func TestCompletedFetchWithoutPeriodOrAccountDisappearsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.accounts(fAcc{ID: "acc_1", Type: "current"})
	e.respond(e.fetch(1, "acc_1", nil), "/transactions", body(fBody{Transactions: []json.RawMessage{txn("tx_1", "acc_1", -100, jan5)}}))
	e.catchUp()
	jan := &period{date("2030-01-01"), date("2030-02-01")}
	// Completed and empty, but with no period, then with no account.
	e.complete(e.fetch(2, "acc_1", nil))
	e.complete(e.fetch(3, "", jan))
	if st := e.catchUp(); st.Disappeared != 0 {
		t.Fatalf("stats %+v", st)
	}
	accID := wantAccountID(fakeSource, "acc_1")
	if got := e.txn(wantTxnID(accID, fakeSource, "tx_1")); got.DisappearedAt != nil {
		t.Fatalf("disappeared_at set by a fetch with no period or no account: %+v", got)
	}
	if r := e.recon(accID); r.RunningSumMinor != -100 {
		t.Fatalf("running sum %d", r.RunningSumMinor)
	}
	// The same empty fetch with an account and a period does disappear it, so the two above
	// were refused for the right reason.
	e.complete(e.fetch(4, "acc_1", jan))
	if st := e.catchUp(); st.Disappeared != 1 {
		t.Fatalf("control: stats %+v", st)
	}
}

// flatRows is two made-up rows in month of 2030 whose money in equals money out.
func flatRows(month time.Month) []importertest.Row {
	day := func(d int) string { return time.Date(2030, month, d, 0, 0, 0, 0, time.UTC).Format("02 Jan 06") }
	return []importertest.Row{
		{Date: day(4), Desc: "MADE UP REFUND", Type: "FPI", In: 3000},
		{Date: day(9), Desc: "MADE UP SHOP", Type: "DEB", Out: 3000},
	}
}

func TestSkippedMonthWithEqualBalancesIsAGapBetweenExactPeriods(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addFileAccount("halifax-current")
	// January closes at 500.00; March opens there. February, money in equal to money out, is
	// missing.
	e.importFile("halifax-current", "halifax-pdf", halifaxPDF(time.January, 40000, halifaxRows(time.January), "11-22-33", "12345678"))
	e.importFile("halifax-current", "halifax-pdf", halifaxPDF(time.March, 50000, halifaxRows(time.March), "11-22-33", "12345678"))
	e.catchUp()
	g := e.gaps("halifax-current")
	if len(g) != 1 || !g[0].AfterDate.Equal(date("2030-01-31")) || !g[0].BeforeDate.Equal(date("2030-03-01")) || g[0].DiffMinor != 0 {
		t.Fatalf("gaps %+v, want one from 31 January to 1 March with difference 0", g)
	}
	if s := e.coverageState("halifax-current"); s != "mismatch" {
		t.Fatalf("coverage state %q with February missing", s)
	}
	e.importFile("halifax-current", "halifax-pdf", halifaxPDF(time.February, 50000, flatRows(time.February), "11-22-33", "12345678"))
	e.catchUp()
	if g := e.gaps("halifax-current"); len(g) != 0 {
		t.Fatalf("February did not close the gap: %+v", g)
	}
	accID := wantAccountID(ledger.SourceManual, "halifax-current")
	if r := e.recon(accID); r.BreakCount != 0 || !sameDay(r.ReconciledThrough, monthEnd(time.March)) {
		t.Fatalf("after February: %+v", r)
	}
	if s := e.coverageState("halifax-current"); s != "reconciled" {
		t.Fatalf("coverage state %q after February", s)
	}
}

func TestRowDatedStatementsWithJoiningBalancesAndADateGapRecordNoGap(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addFileAccount("bank-current")
	// September closes at 97.00; this statement opens there, five weeks later. Row dates cannot
	// say whether anything happened in between.
	e.importFile("bank-current", "manual-csv", sepCSV)
	e.importFile("bank-current", "manual-csv", csvFile(9700, csvRow{"2030-11-10", "DEB", -50, "MADE UP"}))
	e.catchUp()
	if g := e.gaps("bank-current"); len(g) != 0 {
		t.Fatalf("gaps %+v", g)
	}
}

type importDoc struct {
	format string
	body   []byte
}

func assertReconOrderEqual(t *testing.T, a, b store.Reconciliation) {
	t.Helper()
	if a.BreakCount != b.BreakCount {
		t.Fatalf("break_count differs by import order: %d vs %d", a.BreakCount, b.BreakCount)
	}
	if (a.LastCheckOK == nil) != (b.LastCheckOK == nil) || (a.LastCheckOK != nil && *a.LastCheckOK != *b.LastCheckOK) {
		t.Fatalf("last_check_ok differs by import order: %v vs %v", a.LastCheckOK, b.LastCheckOK)
	}
	if (a.LastDiffMinor == nil) != (b.LastDiffMinor == nil) || (a.LastDiffMinor != nil && *a.LastDiffMinor != *b.LastDiffMinor) {
		t.Fatalf("last_diff_minor differs by import order: %v vs %v", a.LastDiffMinor, b.LastDiffMinor)
	}
	if (a.FailedOn == nil) != (b.FailedOn == nil) || (a.FailedOn != nil && !sameDay(a.FailedOn, *b.FailedOn)) {
		t.Fatalf("failed_on differs by import order: %v vs %v", a.FailedOn, b.FailedOn)
	}
	if (a.ReconciledThrough == nil) != (b.ReconciledThrough == nil) || (a.ReconciledThrough != nil && !sameDay(a.ReconciledThrough, *b.ReconciledThrough)) {
		t.Fatalf("reconciled_through differs by import order: %v vs %v", a.ReconciledThrough, b.ReconciledThrough)
	}
}

// Two formats overlapping on the same days keep format-scoped sources and therefore store duplicate
// entries; reconciliation must fail visibly in both import orders instead of reporting reconciled.
func TestOverlappingCrossFormatStatementsFailReconciliationInEitherOrder(t *testing.T) {
	t.Parallel()
	janPDF := halifaxPDF(time.January, 40000, halifaxRows(time.January), "11-22-33", "12345678")
	partialCSV := csvFile(52000,
		csvRow{"2030-01-20", "DEB", -2000, "MADE UP SHOP"},
		csvRow{"2030-02-05", "DEB", -1000, "MADE UP COFFEE"},
	)
	containedCSV := csvFile(40000,
		csvRow{"2030-01-03", "FPI", 12000, "MADE UP PAYROLL"},
		csvRow{"2030-01-20", "DEB", -2000, "MADE UP SHOP"},
	)
	sameDayFlatPDF := halifaxPDF(time.January, 50000, []importertest.Row{
		{Date: "05 Jan 30", Desc: "MADE UP REFUND", Type: "FPI", In: 3000},
		{Date: "05 Jan 30", Desc: "MADE UP SHOP", Type: "DEB", Out: 3000},
	}, "11-22-33", "12345678")
	sameDayFlatCSV := csvFile(50000,
		csvRow{"2030-01-05", "FPI", 3000, "MADE UP REFUND"},
		csvRow{"2030-01-05", "DEB", -3000, "MADE UP SHOP"},
	)

	cases := []struct {
		name        string
		first       importDoc
		second      importDoc
		wantBreaks  int
		wantFailed  time.Time
		wantThrough time.Time
		wantDiff    int64
	}{
		{
			name:        "partial overlap",
			first:       importDoc{"halifax-pdf", janPDF},
			second:      importDoc{"manual-csv", partialCSV},
			wantBreaks:  1,
			wantFailed:  date("2030-01-20"),
			wantThrough: date("2030-01-19"),
			wantDiff:    2000,
		},
		{
			name:        "contained overlap",
			first:       importDoc{"halifax-pdf", janPDF},
			second:      importDoc{"manual-csv", containedCSV},
			wantBreaks:  2,
			wantFailed:  date("2030-01-03"),
			wantThrough: date("2030-01-02"),
			wantDiff:    -12000,
		},
		{
			name:        "same-day zero-sum overlap",
			first:       importDoc{"halifax-pdf", sameDayFlatPDF},
			second:      importDoc{"manual-csv", sameDayFlatCSV},
			wantBreaks:  1,
			wantFailed:  date("2030-01-05"),
			wantThrough: date("2030-01-04"),
			wantDiff:    0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runOrder := func(t *testing.T, docs []importDoc) store.Reconciliation {
				t.Helper()
				e := newEnv(t)
				e.addFileAccount("bank-current")
				for _, d := range docs {
					e.importFile("bank-current", d.format, d.body)
					if st := e.catchUp(); st.FilesRejected != 0 {
						t.Fatalf("unexpected rejection: %+v", st)
					}
				}
				if s := e.coverageState("bank-current"); s != "mismatch" {
					t.Fatalf("coverage state %q, want \"mismatch\"", s)
				}
				accID := wantAccountID(ledger.SourceManual, "bank-current")
				r := e.recon(accID)
				if r.LastCheckOK == nil || *r.LastCheckOK || r.BreakCount != tc.wantBreaks ||
					!sameDay(r.FailedOn, tc.wantFailed) || !sameDay(r.ReconciledThrough, tc.wantThrough) ||
					r.LastDiffMinor == nil || *r.LastDiffMinor != tc.wantDiff {
					t.Fatalf("reconciliation %+v, want ok=false breaks=%d failed_on=%s through=%s diff=%d",
						r, tc.wantBreaks, tc.wantFailed.Format(time.DateOnly), tc.wantThrough.Format(time.DateOnly), tc.wantDiff)
				}
				if diffs := e.renormalise(true); len(diffs) != 0 {
					t.Fatalf("rebuild differs: %+v", diffs)
				}
				return r
			}
			var forward, backward store.Reconciliation
			t.Run("forward", func(t *testing.T) { forward = runOrder(t, []importDoc{tc.first, tc.second}) })
			t.Run("reverse", func(t *testing.T) { backward = runOrder(t, []importDoc{tc.second, tc.first}) })
			if !t.Failed() {
				assertReconOrderEqual(t, forward, backward)
			}
		})
	}

	// Control: non-overlapping statements in different formats whose balances join still reconcile
	// in both orders.
	t.Run("non-overlapping cross-format joins cleanly", func(t *testing.T) {
		janCSV := csvFile(40000,
			csvRow{"2030-01-03", "FPI", 12000, "MADE UP PAYROLL"},
			csvRow{"2030-01-20", "DEB", -2000, "MADE UP SHOP"},
		)
		febPDF := halifaxPDF(time.February, 50000, halifaxRows(time.February), "11-22-33", "12345678")
		for name, docs := range map[string][]importDoc{
			"csv then pdf": {{"manual-csv", janCSV}, {"halifax-pdf", febPDF}},
			"pdf then csv": {{"halifax-pdf", febPDF}, {"manual-csv", janCSV}},
		} {
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.addFileAccount("bank-current")
				for _, d := range docs {
					e.importFile("bank-current", d.format, d.body)
					e.catchUp()
				}
				if s := e.coverageState("bank-current"); s != "reconciled" {
					t.Fatalf("coverage state %q, want reconciled", s)
				}
				accID := wantAccountID(ledger.SourceManual, "bank-current")
				if r := e.recon(accID); r.BreakCount != 0 || r.FailedOn != nil || !sameDay(r.ReconciledThrough, monthEnd(time.February)) {
					t.Fatalf("reconciliation %+v", r)
				}
			})
		}
	})
}

// Re-importing an overlapping CSV after editing a row's description, amount or running balance
// leaves both versions stored; reconciliation must fail visibly in both import orders.
func TestOverlappingCorrectedCSVStatementsFailReconciliationInEitherOrder(t *testing.T) {
	t.Parallel()
	orig := csvFile(10000,
		csvRow{"2030-01-03", "DEB", -500, "MADE UP TYPO"},
		csvRow{"2030-01-10", "DEB", -1000, "MADE UP OTHER"},
	)
	origCycle := csvFile(10000,
		csvRow{"2030-01-05", "FPI", 3000, "MADE UP REFUND TYPO"},
		csvRow{"2030-01-05", "DEB", -3000, "MADE UP SHOP TYPO"},
	)
	cases := []struct {
		name        string
		orig        []byte
		corrected   []byte
		wantBreaks  int
		wantFailed  time.Time
		wantThrough time.Time
		wantDiff    *int64
	}{
		{
			name: "description changed",
			orig: orig,
			corrected: csvFile(10000,
				csvRow{"2030-01-03", "DEB", -500, "MADE UP FIXED"},
				csvRow{"2030-01-10", "DEB", -1000, "MADE UP OTHER"},
			),
			wantBreaks:  1,
			wantFailed:  date("2030-01-03"),
			wantThrough: date("2030-01-02"),
			wantDiff:    new(int64(500)),
		},
		{
			name: "amount and running balance changed",
			orig: orig,
			corrected: csvFile(10000,
				csvRow{"2030-01-03", "DEB", -600, "MADE UP TYPO"},
				csvRow{"2030-01-10", "DEB", -1000, "MADE UP OTHER"},
			),
			wantBreaks:  2,
			wantFailed:  date("2030-01-03"),
			wantThrough: date("2030-01-02"),
			wantDiff:    new(int64(500)),
		},
		{
			name: "opening balance shifted",
			orig: orig,
			corrected: csvFile(20000,
				csvRow{"2030-01-03", "DEB", -500, "MADE UP TYPO"},
				csvRow{"2030-01-10", "DEB", -1000, "MADE UP OTHER"},
			),
			wantBreaks:  2,
			wantFailed:  date("2030-01-03"),
			wantThrough: date("2030-01-02"),
		},
		{
			name: "balanced cycle descriptions changed",
			orig: origCycle,
			corrected: csvFile(10000,
				csvRow{"2030-01-05", "FPI", 3000, "MADE UP REFUND FIXED"},
				csvRow{"2030-01-05", "DEB", -3000, "MADE UP SHOP FIXED"},
			),
			wantBreaks:  1,
			wantFailed:  date("2030-01-05"),
			wantThrough: date("2030-01-04"),
			wantDiff:    new(int64(0)),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runOrder := func(t *testing.T, files [][]byte) store.Reconciliation {
				t.Helper()
				e := newEnv(t)
				e.addFileAccount("bank-current")
				for _, body := range files {
					e.importFile("bank-current", "manual-csv", body)
					if st := e.catchUp(); st.FilesRejected != 0 {
						t.Fatalf("unexpected rejection: %+v", st)
					}
				}
				if s := e.coverageState("bank-current"); s != "mismatch" {
					t.Fatalf("coverage state %q, want \"mismatch\"", s)
				}
				accID := wantAccountID(ledger.SourceManual, "bank-current")
				r := e.recon(accID)
				if r.LastCheckOK == nil || *r.LastCheckOK || r.BreakCount != tc.wantBreaks ||
					!sameDay(r.FailedOn, tc.wantFailed) || !sameDay(r.ReconciledThrough, tc.wantThrough) {
					t.Fatalf("reconciliation %+v, want ok=false breaks=%d failed_on=%s through=%s",
						r, tc.wantBreaks, tc.wantFailed.Format(time.DateOnly), tc.wantThrough.Format(time.DateOnly))
				}
				if tc.wantDiff != nil && (r.LastDiffMinor == nil || *r.LastDiffMinor != *tc.wantDiff) {
					t.Fatalf("last_diff_minor %v, want %d", r.LastDiffMinor, *tc.wantDiff)
				}
				if diffs := e.renormalise(true); len(diffs) != 0 {
					t.Fatalf("rebuild differs: %+v", diffs)
				}
				return r
			}
			var forward, backward store.Reconciliation
			t.Run("original then corrected", func(t *testing.T) { forward = runOrder(t, [][]byte{tc.orig, tc.corrected}) })
			t.Run("corrected then original", func(t *testing.T) { backward = runOrder(t, [][]byte{tc.corrected, tc.orig}) })
			if !t.Failed() {
				assertReconOrderEqual(t, forward, backward)
			}
		})
	}
}

// Same-day split CSV fragments (100->200->150->50) followed by a next-day CSV opening at 50 must
// reconcile with zero gaps in every import order.
func TestSameDaySplitCSVFragmentsReconcileInAllOrders(t *testing.T) {
	t.Parallel()
	f1 := csvFile(100, csvRow{"2030-01-10", "FPI", 100, "MADE UP MORNING"})
	f2 := csvFile(200, csvRow{"2030-01-10", "DEB", -50, "MADE UP MIDDAY"})
	f3 := csvFile(150, csvRow{"2030-01-10", "DEB", -100, "MADE UP EVENING"})
	next := csvFile(50, csvRow{"2030-01-11", "DEB", -30, "MADE UP NEXT"})

	frags := [][]byte{f1, f2, f3}
	perms := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, p := range perms {
		t.Run(fmt.Sprintf("perm_%d%d%d", p[0], p[1], p[2]), func(t *testing.T) {
			e := newEnv(t)
			e.addFileAccount("bank-current")
			for _, idx := range p {
				e.importFile("bank-current", "manual-csv", frags[idx])
				if st := e.catchUp(); st.FilesRejected != 0 {
					t.Fatalf("unexpected rejection: %+v", st)
				}
			}
			e.importFile("bank-current", "manual-csv", next)
			if st := e.catchUp(); st.FilesRejected != 0 {
				t.Fatalf("unexpected rejection: %+v", st)
			}
			if g := e.gaps("bank-current"); len(g) != 0 {
				t.Fatalf("spurious gaps: %+v", g)
			}
			if s := e.coverageState("bank-current"); s != "reconciled" {
				t.Fatalf("coverage state %q, want reconciled", s)
			}
			accID := wantAccountID(ledger.SourceManual, "bank-current")
			r := e.recon(accID)
			if r.LastCheckOK == nil || !*r.LastCheckOK || r.BreakCount != 0 || r.FailedOn != nil ||
				!sameDay(r.ReconciledThrough, date("2030-01-11")) {
				t.Fatalf("reconciliation %+v", r)
			}
			if diffs := e.renormalise(true); len(diffs) != 0 {
				t.Fatalf("rebuild differs: %+v", diffs)
			}
		})
	}
}

// A same-day partial CSV that is an identical subset of a full-day CSV (prefix or suffix) plus a
// next-day CSV, and two disjoint same-day round-trip CSV fragments revisiting the same balance,
// must both reconcile with zero gaps in every import order.
func TestSameDaySubsetAndRoundTripCSVFragmentsReconcileInAllOrders(t *testing.T) {
	t.Parallel()
	full := csvFile(100,
		csvRow{"2030-01-10", "FPI", 50, "MADE UP MORNING"},
		csvRow{"2030-01-10", "FPI", 50, "MADE UP AFTERNOON"},
	)
	partialPrefix := csvFile(100, csvRow{"2030-01-10", "FPI", 50, "MADE UP MORNING"})
	partialSuffix := csvFile(150, csvRow{"2030-01-10", "FPI", 50, "MADE UP AFTERNOON"})
	prev := csvFile(50, csvRow{"2030-01-09", "FPI", 50, "MADE UP PREV"})
	next := csvFile(200, csvRow{"2030-01-11", "FPI", 50, "MADE UP NEXT"})

	runClean := func(t *testing.T, files [][]byte, wantThrough time.Time) {
		t.Helper()
		e := newEnv(t)
		e.addFileAccount("bank-current")
		for _, body := range files {
			e.importFile("bank-current", "manual-csv", body)
			if st := e.catchUp(); st.FilesRejected != 0 {
				t.Fatalf("unexpected rejection: %+v", st)
			}
		}
		if g := e.gaps("bank-current"); len(g) != 0 {
			t.Fatalf("spurious gaps: %+v", g)
		}
		if s := e.coverageState("bank-current"); s != "reconciled" {
			t.Fatalf("coverage state %q, want reconciled", s)
		}
		accID := wantAccountID(ledger.SourceManual, "bank-current")
		r := e.recon(accID)
		if r.LastCheckOK == nil || !*r.LastCheckOK || r.BreakCount != 0 || r.FailedOn != nil ||
			!sameDay(r.ReconciledThrough, wantThrough) {
			t.Fatalf("reconciliation %+v", r)
		}
		if diffs := e.renormalise(true); len(diffs) != 0 {
			t.Fatalf("rebuild differs: %+v", diffs)
		}
	}

	perms3 := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	prefixDocs := [][]byte{full, partialPrefix, next}
	for _, p := range perms3 {
		t.Run(fmt.Sprintf("prefix_subset_%d%d%d", p[0], p[1], p[2]), func(t *testing.T) {
			runClean(t, [][]byte{prefixDocs[p[0]], prefixDocs[p[1]], prefixDocs[p[2]]}, date("2030-01-11"))
		})
	}
	suffixDocs := [][]byte{full, partialSuffix, next}
	for _, p := range perms3 {
		t.Run(fmt.Sprintf("suffix_subset_%d%d%d", p[0], p[1], p[2]), func(t *testing.T) {
			runClean(t, [][]byte{prev, suffixDocs[p[0]], suffixDocs[p[1]], suffixDocs[p[2]]}, date("2030-01-11"))
		})
	}

	morning := csvFile(100,
		csvRow{"2030-01-05", "FPI", 30, "MADE UP MORNING IN"},
		csvRow{"2030-01-05", "DEB", -30, "MADE UP MORNING OUT"},
	)
	afternoon := csvFile(100,
		csvRow{"2030-01-05", "FPI", 20, "MADE UP AFTERNOON IN"},
		csvRow{"2030-01-05", "DEB", -20, "MADE UP AFTERNOON OUT"},
	)
	nextDay := csvFile(100, csvRow{"2030-01-06", "DEB", -10, "MADE UP NEXT"})
	t.Run("disjoint_round_trips_morning_then_afternoon", func(t *testing.T) {
		runClean(t, [][]byte{morning, afternoon, nextDay}, date("2030-01-06"))
	})
	t.Run("disjoint_round_trips_afternoon_then_morning", func(t *testing.T) {
		runClean(t, [][]byte{afternoon, morning, nextDay}, date("2030-01-06"))
	})
}
