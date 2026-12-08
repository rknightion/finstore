package ledger_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/rknightion/finstore/internal/importer"
	"github.com/rknightion/finstore/internal/ledger"
)

const fakeFreetradeFormat = "fake-freetrade"

// Double-entry balance conservation across creates, amount edits, status transitions
// (pending/settled/declined), and completed-fetch disappearances/returns in PostgreSQL.
func TestPropertyLedgerDoubleEntryConservation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	statuses := []string{"settled", "pending", "declined"}
	win := &period{
		start: time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC),
		end:   time.Date(2030, time.February, 1, 0, 0, 0, 0, time.UTC),
	}

	iter := 0
	var runID int64 = 100
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		keyA := fmt.Sprintf("prop_a_%d", iter)
		keyB := fmt.Sprintf("prop_b_%d", iter)
		e.accounts(fAcc{ID: keyA, Type: "current"}, fAcc{ID: keyB, Type: "current"})
		e.catchUp()

		idA := wantAccountID(fakeSource, keyA)
		idB := wantAccountID(fakeSource, keyB)

		type legState struct {
			amt         int64
			status      string
			disappeared bool
			created     time.Time
		}
		legs := map[string]*legState{}
		nSteps := rapid.IntRange(1, 3).Draw(rt, "nSteps")
		txSeq := 0

		for step := range nSteps {
			op := rapid.IntRange(0, 2).Draw(rt, "op")
			if len(legs) == 0 {
				op = 0
			}
			switch op {
			case 0: // Create a balanced double-entry transfer: -amt on A, +amt on B.
				txSeq++
				txKey := fmt.Sprintf("t_%d_%d", iter, txSeq)
				amt := rapid.Int64Range(-50_000, 50_000).Draw(rt, "amt")
				st := rapid.SampledFrom(statuses).Draw(rt, "status")
				created := jan5.Add(time.Duration(step) * time.Hour)
				runID++
				e.respond(e.fetch(runID, keyA, nil), "/transactions", body(fBody{
					Transactions: []json.RawMessage{statusTxn(txKey, keyA, -amt, created, st)},
				}))
				e.respond(e.fetch(runID, keyB, nil), "/transactions", body(fBody{
					Transactions: []json.RawMessage{statusTxn(txKey, keyB, amt, created, st)},
				}))
				legs[txKey] = &legState{amt: amt, status: st, created: created}

			case 1: // Edit an existing transfer's amount and/or status on both legs.
				keys := make([]string, 0, len(legs))
				for k := range legs {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				txKey := rapid.SampledFrom(keys).Draw(rt, "editKey")
				cur := legs[txKey]
				newAmt := rapid.Int64Range(-50_000, 50_000).Draw(rt, "newAmt")
				newSt := rapid.SampledFrom(statuses).Draw(rt, "newStatus")
				runID++
				e.respond(e.fetch(runID, keyA, nil), "/transactions", body(fBody{
					Transactions: []json.RawMessage{statusTxn(txKey, keyA, -newAmt, cur.created, newSt)},
				}))
				e.respond(e.fetch(runID, keyB, nil), "/transactions", body(fBody{
					Transactions: []json.RawMessage{statusTxn(txKey, keyB, newAmt, cur.created, newSt)},
				}))
				cur.amt = newAmt
				cur.status = newSt

			case 2: // Completed fetch over January containing a random subset of transfers (tests disappearance & return).
				keys := make([]string, 0, len(legs))
				for k := range legs {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				var rawA, rawB []json.RawMessage
				for _, k := range keys {
					cur := legs[k]
					keep := rapid.Bool().Draw(rt, "keep_"+k)
					if keep {
						rawA = append(rawA, statusTxn(k, keyA, -cur.amt, cur.created, cur.status))
						rawB = append(rawB, statusTxn(k, keyB, cur.amt, cur.created, cur.status))
						cur.disappeared = false
					} else {
						cur.disappeared = true
					}
				}
				runID++
				fA := e.fetch(runID, keyA, win)
				e.respond(fA, "/transactions", body(fBody{Transactions: rawA}))
				e.complete(fA)
				fB := e.fetch(runID, keyB, win)
				e.respond(fB, "/transactions", body(fBody{Transactions: rawB}))
				e.complete(fB)
			}

			e.catchUp()

			var wantA, wantB int64
			for _, cur := range legs {
				if cur.disappeared || cur.status == "declined" {
					continue
				}
				wantA -= cur.amt
				wantB += cur.amt
			}
			gotA := e.recon(idA).RunningSumMinor
			gotB := e.recon(idB).RunningSumMinor
			if gotA != wantA || gotB != wantB {
				rt.Fatalf("iter %d step %d: running sums = (%d, %d), want (%d, %d)", iter, step, gotA, gotB, wantA, wantB)
			}
			if gotA+gotB != 0 {
				rt.Fatalf("iter %d step %d: double-entry conservation violated: %d + %d = %d", iter, step, gotA, gotB, gotA+gotB)
			}
		}
	})
}

// Idempotent statement imports: importing a contiguous set of manual-csv statements in any order
// conserves the net balance, re-importing the same statements changes nothing, and replaying from
// raw reproduces the identical core state.
func TestPropertyLedgerIdempotentImportAndReplay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	baseDay := time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)

	iter := 0
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		slug := fmt.Sprintf("prop-csv-%d", iter)
		e.addFileAccount(slug)
		e.catchUp()
		accID := wantAccountID(ledger.SourceManual, slug)

		nStmts := rapid.IntRange(1, 3).Draw(rt, "nStmts")
		opening := rapid.Int64Range(-100_000, 100_000).Draw(rt, "opening")
		curBal := opening
		curDay := baseDay
		var totalRows int
		var netAmount int64

		files := make([][]byte, 0, nStmts)
		for s := range nStmts {
			nRows := rapid.IntRange(1, 3).Draw(rt, "nRows")
			rows := make([]csvRow, 0, nRows)
			stmtOpen := curBal
			for r := range nRows {
				amt := rapid.Int64Range(-10_000, 10_000).Draw(rt, "amt")
				if amt == 0 {
					amt = 100
				}
				curBal += amt
				netAmount += amt
				rows = append(rows, csvRow{
					date:   curDay.Format(time.DateOnly),
					typ:    "DEB",
					amount: amt,
					desc:   fmt.Sprintf("MADE UP S%d R%d", s, r),
				})
				curDay = curDay.AddDate(0, 0, 1)
				totalRows++
			}
			files = append(files, csvFile(stmtOpen, rows...))
		}

		order := rapid.Permutation(slices.Clone(files)).Draw(rt, "importOrder")
		for _, f := range order {
			e.importFile(slug, string(importer.FormatManualCSV), f)
		}
		if st := e.catchUp(); st.FilesRejected != 0 {
			rt.Fatalf("iter %d: unexpected rejection: %v", iter, st.Rejections)
		}

		if got := e.countTxns(accID); got != totalRows {
			rt.Fatalf("iter %d: txn count = %d, want %d", iter, got, totalRows)
		}
		var storedSum int64
		if err := e.app.DB().QueryRow(ctx,
			`SELECT coalesce(sum(amount_minor), 0) FROM core.transaction WHERE account_id = $1`, accID).Scan(&storedSum); err != nil {
			rt.Fatal(err)
		}
		if storedSum != netAmount || curBal-opening != storedSum {
			rt.Fatalf("iter %d: balance conservation failed: storedSum=%d net=%d closing-opening=%d",
				iter, storedSum, netAmount, curBal-opening)
		}
		recBefore := e.recon(accID)
		gapsBefore := e.gaps(slug)
		if recBefore.BreakCount != 0 || recBefore.LastCheckOK == nil || !*recBefore.LastCheckOK || len(gapsBefore) != 0 {
			rt.Fatalf("iter %d: contiguous statements did not reconcile: rec=%+v gaps=%+v", iter, recBefore, gapsBefore)
		}

		// Re-importing the exact same statements in another order is idempotent: no new
		// transactions, no new versions, no gaps, and unchanged reconciliation verdict.
		reOrder := rapid.Permutation(slices.Clone(files)).Draw(rt, "reImportOrder")
		for _, f := range reOrder {
			e.importFile(slug, string(importer.FormatManualCSV), f)
		}
		if st := e.catchUp(); st.FilesRejected != 0 || st.TransactionsCreated != 0 || st.TransactionsChanged != 0 {
			rt.Fatalf("iter %d: idempotent re-import mutated transactions: %+v", iter, st)
		}
		if got := e.countTxns(accID); got != totalRows {
			rt.Fatalf("iter %d: txn count after re-import = %d, want %d", iter, got, totalRows)
		}
		recAfter := e.recon(accID)
		if recAfter.BreakCount != recBefore.BreakCount || !sameDay(recAfter.ReconciledThrough, *recBefore.ReconciledThrough) ||
			recAfter.LastCheckOK == nil || !*recAfter.LastCheckOK || len(e.gaps(slug)) != 0 {
			rt.Fatalf("iter %d: reconciliation changed on re-import: before=%+v after=%+v", iter, recBefore, recAfter)
		}
	})

	// Full replay from raw must produce zero diffs against the incrementally projected core.
	if diffs := e.renormalise(true); len(diffs) != 0 {
		t.Fatalf("replay after property imports differs: %+v", diffs)
	}
}

// Freetrade accounts reconcile by closing_cash: unchecked while open, passing once ended with zero
// net cash on or before ended_on, and failing with diff = -cash when residual cash remains.
func TestFreetradeClosingCashConservation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.l = ledger.New(nil, map[string]ledger.FileNormaliser{
		string(importer.FormatManualCSV): importer.Normaliser{},
	}, time.UTC, slog.New(slog.NewJSONHandler(e.logs, nil)), nil, ledger.WithInvestmentNormalisers(map[string]ledger.InvestmentNormaliser{
		fakeFreetradeFormat: fakeInvestment{ledger.ProviderFreetrade},
	}))
	e.platform("ft", ledger.ProviderFreetrade)

	ftFile := func(events ...ledger.InvestmentEventRec) ledger.InvestmentResult {
		return ledger.InvestmentResult{
			Kind:     ledger.InvestmentKindLedger,
			Accounts: []ledger.InvestmentAccountRec{{AccountKey: ledger.ProductSIPP, Product: ledger.ProductSIPP}},
			Events:   events,
			RowCount: len(events),
		}
	}
	if st := e.invest("ft", fakeFreetradeFormat, ftFile(
		cashRow(ledger.ProductSIPP, "F1", ledger.EventContribution, "2030-01-05", 5000),
		cashRow(ledger.ProductSIPP, "F2", ledger.EventWithdrawal, "2030-01-10", -5000),
		// Event after the end date must not affect the closing cash check.
		cashRow(ledger.ProductSIPP, "F3", ledger.EventInterest, "2030-03-01", 700),
	)); st.FilesRejected != 0 {
		t.Fatalf("freetrade import rejected: %v", st.Rejections)
	}
	// Open account has nothing checkable yet.
	e.wantRecon("ft-sipp", nil, nil, "", 0)

	// Ended with net cash == 0 on or before ended_on passes.
	e.end("ft-sipp", ptr("2030-02-01"))
	e.wantRecon("ft-sipp", ptr(true), ptr(int64(0)), "2030-02-01", 0)

	// Moving the end date past F3 leaves +700 cash -> mismatch with diff = -700.
	e.end("ft-sipp", ptr("2030-04-01"))
	e.wantRecon("ft-sipp", ptr(false), ptr(int64(-700)), "2030-02-01", 1)
}
