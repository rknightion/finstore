package ledger

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"pgregory.net/rapid"

	"github.com/rknightion/finstore/internal/store"
)

func fileRow(day string, amount, balance int64, source string) store.DayRow {
	d, err := time.Parse(time.DateOnly, day)
	if err != nil {
		panic(err)
	}
	return store.DayRow{
		TxnDate:     d,
		AmountMinor: amount,
		Source:      source,
		Content:     json.RawMessage(fmt.Sprintf(`{"balance":%d}`, balance)),
	}
}

func makeStmt(accID uuid.UUID, seq int64, first, last string, open, closeBal int64, exact bool) store.Statement {
	f, err := time.Parse(time.DateOnly, first)
	if err != nil {
		panic(err)
	}
	l, err := time.Parse(time.DateOnly, last)
	if err != nil {
		panic(err)
	}
	return store.Statement{
		AccountID:    accID,
		RawSeq:       seq,
		FirstDate:    f,
		LastDate:     l,
		OpeningMinor: open,
		ClosingMinor: closeBal,
		ExactPeriod:  exact,
	}
}

func TestCheckFileChainsOverlapsAndConflicts(t *testing.T) {
	accID := uuid.MustParse("11111111-1111-5111-8111-111111111111")
	const pdfSrc = "import:halifax-pdf"
	const csvSrc = "import:manual-csv"
	day := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	t.Run("cross-format partial overlap fails identically in both orders", func(t *testing.T) {
		s1 := makeStmt(accID, 1, "2030-01-01", "2030-01-31", 40000, 50000, true)
		s2 := makeStmt(accID, 2, "2030-01-20", "2030-02-05", 52000, 49000, false)
		rows := []store.DayRow{
			fileRow("2030-01-03", 12000, 52000, pdfSrc),
			fileRow("2030-01-20", -2000, 50000, pdfSrc),
			fileRow("2030-01-20", -2000, 50000, csvSrc),
			fileRow("2030-02-05", -1000, 49000, csvSrc),
		}
		_, _, chainsA := statementChains(orderStatements([]store.Statement{s1, s2}))
		breaksA := checkFileChains(chainsA, rows, nil)
		s1b, s2b := s1, s2
		s1b.RawSeq, s2b.RawSeq = 2, 1
		_, _, chainsB := statementChains(orderStatements([]store.Statement{s2b, s1b}))
		rowsB := slices.Clone(rows)
		rowsB[1], rowsB[2] = rowsB[2], rowsB[1]
		breaksB := checkFileChains(chainsB, rowsB, nil)

		if len(breaksA) != 1 || !breaksA[0].date.Equal(day("2030-01-20")) || breaksA[0].diff != 2000 {
			t.Fatalf("breaksA = %+v, want [{2030-01-20 2000}]", breaksA)
		}
		if !slices.Equal(breaksA, breaksB) {
			t.Fatalf("order mismatch: %+v vs %+v", breaksA, breaksB)
		}
	})

	t.Run("cross-format same-day zero-sum overlap fails via source check", func(t *testing.T) {
		s1 := makeStmt(accID, 1, "2030-01-01", "2030-01-31", 50000, 50000, true)
		s2 := makeStmt(accID, 2, "2030-01-05", "2030-01-05", 50000, 50000, false)
		rows := []store.DayRow{
			fileRow("2030-01-05", 3000, 53000, pdfSrc),
			fileRow("2030-01-05", -3000, 50000, pdfSrc),
			fileRow("2030-01-05", 3000, 53000, csvSrc),
			fileRow("2030-01-05", -3000, 50000, csvSrc),
		}
		_, _, chains := statementChains(orderStatements([]store.Statement{s1, s2}))
		breaks := checkFileChains(chains, rows, nil)
		if len(breaks) != 1 || !breaks[0].date.Equal(day("2030-01-05")) || breaks[0].diff != 0 {
			t.Fatalf("breaks = %+v, want [{2030-01-05 0}]", breaks)
		}
	})

	t.Run("corrected CSV description or amount fails identically in both orders", func(t *testing.T) {
		sOrig := makeStmt(accID, 1, "2030-01-03", "2030-01-10", 10000, 8500, false)
		sEdit := makeStmt(accID, 2, "2030-01-03", "2030-01-10", 10000, 8400, false)
		sNext := makeStmt(accID, 3, "2030-01-20", "2030-01-20", 8400, 8000, false)
		rows := []store.DayRow{
			fileRow("2030-01-03", -500, 9500, csvSrc),
			fileRow("2030-01-03", -600, 9400, csvSrc),
			fileRow("2030-01-10", -1000, 8500, csvSrc),
			fileRow("2030-01-10", -1000, 8400, csvSrc),
			fileRow("2030-01-20", -400, 8000, csvSrc),
		}
		gapsA, _, chainsA := statementChains(orderStatements([]store.Statement{sOrig, sEdit, sNext}))
		breaksA := checkFileChains(chainsA, rows, nil)

		sOrigB, sEditB := sOrig, sEdit
		sOrigB.RawSeq, sEditB.RawSeq = 2, 1
		gapsB, _, chainsB := statementChains(orderStatements([]store.Statement{sEditB, sOrigB, sNext}))
		breaksB := checkFileChains(chainsB, rows, nil)

		if len(gapsA) != len(gapsB) {
			t.Fatalf("gaps depend on raw_seq order: %+v vs %+v", gapsA, gapsB)
		}
		if len(breaksA) != 2 || !breaksA[0].date.Equal(day("2030-01-03")) || breaksA[0].diff != 500 ||
			!breaksA[1].date.Equal(day("2030-01-10")) {
			t.Fatalf("breaksA = %+v", breaksA)
		}
		if !slices.Equal(breaksA, breaksB) {
			t.Fatalf("breaks depend on raw_seq order: %+v vs %+v", breaksA, breaksB)
		}
	})

	t.Run("disconnected zero-sum loop on a day is rejected", func(t *testing.T) {
		s := makeStmt(accID, 1, "2030-01-03", "2030-01-03", 10000, 9500, false)
		rows := []store.DayRow{
			fileRow("2030-01-03", -500, 9500, csvSrc),
			fileRow("2030-01-03", 200, 9900, csvSrc),
			fileRow("2030-01-03", -200, 9700, csvSrc),
		}
		_, _, chains := statementChains(orderStatements([]store.Statement{s}))
		breaks := checkFileChains(chains, rows, nil)
		if len(breaks) != 1 || !breaks[0].date.Equal(day("2030-01-03")) {
			t.Fatalf("disconnected loop was not caught: %+v", breaks)
		}
	})

	t.Run("same-day split statements and mid-day part-month cutoff pass", func(t *testing.T) {
		// S1 covers morning of Jan 10 (10000 -> 9000), S2 covers afternoon of Jan 10 to Jan 20 (9000 -> 7000).
		s1 := makeStmt(accID, 1, "2030-01-10", "2030-01-10", 10000, 9000, false)
		s2 := makeStmt(accID, 2, "2030-01-10", "2030-01-20", 9000, 7000, false)
		rows := []store.DayRow{
			fileRow("2030-01-10", -1000, 9000, csvSrc),
			fileRow("2030-01-10", -1500, 7500, csvSrc),
			fileRow("2030-01-20", -500, 7000, csvSrc),
		}
		gaps, _, chains := statementChains(orderStatements([]store.Statement{s1, s2}))
		if len(gaps) != 0 {
			t.Fatalf("unexpected gaps: %+v", gaps)
		}
		if breaks := checkFileChains(chains, rows, nil); len(breaks) != 0 {
			t.Fatalf("same-day split failed: %+v", breaks)
		}

		// Part-month PDF ends mid-day on Jan 20; full-month PDF has another row later on Jan 20.
		part := makeStmt(accID, 1, "2030-01-01", "2030-01-20", 40000, 50000, true)
		full := makeStmt(accID, 2, "2030-01-01", "2030-01-31", 40000, 49200, true)
		pdfRows := []store.DayRow{
			fileRow("2030-01-03", 12000, 52000, pdfSrc),
			fileRow("2030-01-20", -2000, 50000, pdfSrc),
			fileRow("2030-01-20", -300, 49700, pdfSrc),
			fileRow("2030-01-28", -500, 49200, pdfSrc),
		}
		_, _, pdfChains := statementChains(orderStatements([]store.Statement{part, full}))
		if breaks := checkFileChains(pdfChains, pdfRows, nil); len(breaks) != 0 {
			t.Fatalf("mid-day part-month cutoff failed: %+v", breaks)
		}
	})

	t.Run("conflicting empty PDFs fail and clean empty PDF passes", func(t *testing.T) {
		e1 := makeStmt(accID, 1, "2030-02-01", "2030-02-28", 50000, 50000, true)
		e2 := makeStmt(accID, 2, "2030-02-01", "2030-02-28", 51000, 51000, true)
		_, _, cleanChains := statementChains(orderStatements([]store.Statement{e1}))
		if breaks := checkFileChains(cleanChains, nil, nil); len(breaks) != 0 {
			t.Fatalf("clean empty PDF failed: %+v", breaks)
		}
		_, _, conflictChains := statementChains(orderStatements([]store.Statement{e1, e2}))
		breaks := checkFileChains(conflictChains, nil, nil)
		if len(breaks) != 1 || !breaks[0].date.Equal(day("2030-02-01")) || breaks[0].diff != 1000 {
			t.Fatalf("conflicting empty PDFs: %+v", breaks)
		}
	})

	t.Run("ended_on mid-statement skips post-end closing check and post-end rows", func(t *testing.T) {
		s := makeStmt(accID, 1, "2030-01-01", "2030-01-31", 100000, 344151, true)
		end := day("2030-01-08")
		rows := []store.DayRow{fileRow("2030-01-02", -1250, 98750, pdfSrc)}
		_, _, chains := statementChains(orderStatements([]store.Statement{s}))
		if breaks := checkFileChains(chains, rows, &end); len(breaks) != 0 {
			t.Fatalf("mid-statement ended_on failed: %+v", breaks)
		}
		// Ended before the first row of the statement (zero rows on or before end).
		earlyEnd := day("2030-01-01")
		if breaks := checkFileChains(chains, nil, &earlyEnd); len(breaks) != 0 {
			t.Fatalf("pre-row ended_on failed: %+v", breaks)
		}
	})

	t.Run("statement bounds disagreeing with clean chain balances fail", func(t *testing.T) {
		// Jan PDF covers Jan 1..31 closing at 50000; an overlapping empty PDF for Jan 21..31 claims 51000.
		s1 := makeStmt(accID, 1, "2030-01-01", "2030-01-31", 40000, 50000, true)
		s2 := makeStmt(accID, 2, "2030-01-21", "2030-01-31", 51000, 51000, true)
		rows := []store.DayRow{
			fileRow("2030-01-03", 12000, 52000, pdfSrc),
			fileRow("2030-01-20", -2000, 50000, pdfSrc),
		}
		_, _, chains := statementChains(orderStatements([]store.Statement{s1, s2}))
		breaks := checkFileChains(chains, rows, nil)
		if len(breaks) != 2 || !breaks[0].date.Equal(day("2030-01-21")) || breaks[0].diff != 1000 ||
			!breaks[1].date.Equal(day("2030-01-31")) || breaks[1].diff != 1000 {
			t.Fatalf("disagreeing statement bounds: %+v", breaks)
		}
	})
}

func TestPropertyFileChainsCatchDuplicatedRows(t *testing.T) {
	accID := uuid.MustParse("11111111-1111-5111-8111-111111111111")
	baseDay := time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		opening := rapid.Int64Range(-100_000, 100_000).Draw(rt, "opening")
		nDays := rapid.IntRange(1, 5).Draw(rt, "nDays")
		bal := opening
		cur := baseDay
		var rows []store.DayRow
		for d := range nDays {
			if d > 0 {
				cur = cur.AddDate(0, 0, rapid.IntRange(1, 4).Draw(rt, "step"))
			}
			nRows := rapid.IntRange(1, 3).Draw(rt, "nRows")
			for range nRows {
				amt := rapid.Int64Range(-10_000, 10_000).Draw(rt, "amt")
				if amt == 0 {
					amt = 100
				}
				bal += amt
				rows = append(rows, store.DayRow{
					TxnDate:     cur,
					AmountMinor: amt,
					Source:      "import:manual-csv",
					Content:     json.RawMessage(fmt.Sprintf(`{"balance":%d}`, bal)),
				})
			}
		}
		s := store.Statement{
			AccountID:    accID,
			RawSeq:       1,
			FirstDate:    rows[0].TxnDate,
			LastDate:     rows[len(rows)-1].TxnDate,
			OpeningMinor: opening,
			ClosingMinor: bal,
		}
		_, _, chains := statementChains(orderStatements([]store.Statement{s}))
		if breaks := checkFileChains(chains, rows, nil); len(breaks) != 0 {
			rt.Fatalf("valid chain failed: %+v", breaks)
		}

		// Duplicating any non-zero row (as an overlapping different-format or edited-description
		// import does) must always produce a break on that row's day.
		dupIdx := rapid.IntRange(0, len(rows)-1).Draw(rt, "dupIdx")
		dup := rows[dupIdx]
		if rapid.Bool().Draw(rt, "otherFormat") {
			dup.Source = "import:halifax-pdf"
		}
		withDup := make([]store.DayRow, 0, len(rows)+1)
		withDup = append(withDup, rows[:dupIdx+1]...)
		withDup = append(withDup, dup)
		withDup = append(withDup, rows[dupIdx+1:]...)

		breaks := checkFileChains(chains, withDup, nil)
		if len(breaks) == 0 || breaks[0].date.Before(dup.TxnDate) {
			rt.Fatalf("duplicated row on %s was not flagged: breaks=%+v", dup.TxnDate.Format(time.DateOnly), breaks)
		}
	})
}
