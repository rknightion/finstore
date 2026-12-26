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

// stmtSnaps builds the balance_snapshot slice importFile records for s: one snapshot per row plus
// the trailing closing snapshot.
func stmtSnaps(s store.Statement, rows ...store.DayRow) []store.StatementBalance {
	out := make([]store.StatementBalance, 0, len(rows)+1)
	for _, r := range rows {
		bal, ok := fileRowBalance(r.Content)
		if !ok {
			panic("fileRow missing balance")
		}
		out = append(out, store.StatementBalance{
			RawSeq:       s.RawSeq,
			OnDate:       r.TxnDate,
			BalanceMinor: bal,
		})
	}
	out = append(out, store.StatementBalance{
		RawSeq:       s.RawSeq,
		OnDate:       s.LastDate,
		BalanceMinor: s.ClosingMinor,
	})
	return out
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
		_, _, chainsA := statementChains(orderStatements([]store.Statement{s1, s2}), rows, nil)
		breaksA := checkFileChains(chainsA, rows, nil, nil)
		s1b, s2b := s1, s2
		s1b.RawSeq, s2b.RawSeq = 2, 1
		rowsB := slices.Clone(rows)
		rowsB[1], rowsB[2] = rowsB[2], rowsB[1]
		_, _, chainsB := statementChains(orderStatements([]store.Statement{s2b, s1b}), rowsB, nil)
		breaksB := checkFileChains(chainsB, rowsB, nil, nil)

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
		_, _, chains := statementChains(orderStatements([]store.Statement{s1, s2}), rows, nil)
		breaks := checkFileChains(chains, rows, nil, nil)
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
		gapsA, _, chainsA := statementChains(orderStatements([]store.Statement{sOrig, sEdit, sNext}), rows, nil)
		breaksA := checkFileChains(chainsA, rows, nil, nil)

		sOrigB, sEditB := sOrig, sEdit
		sOrigB.RawSeq, sEditB.RawSeq = 2, 1
		gapsB, _, chainsB := statementChains(orderStatements([]store.Statement{sEditB, sOrigB, sNext}), rows, nil)
		breaksB := checkFileChains(chainsB, rows, nil, nil)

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
		_, _, chains := statementChains(orderStatements([]store.Statement{s}), rows, nil)
		breaks := checkFileChains(chains, rows, nil, nil)
		if len(breaks) != 1 || !breaks[0].date.Equal(day("2030-01-03")) {
			t.Fatalf("disconnected loop was not caught: %+v", breaks)
		}
	})

	t.Run("same-day split statements and mid-day part-month cutoff pass", func(t *testing.T) {
		// S1 covers morning of Jan 10 (10000 -> 9000), S2 covers afternoon of Jan 10 to Jan 20 (9000 -> 7000).
		s1 := makeStmt(accID, 1, "2030-01-10", "2030-01-10", 10000, 9000, false)
		s2 := makeStmt(accID, 2, "2030-01-10", "2030-01-20", 9000, 7000, false)
		r1 := fileRow("2030-01-10", -1000, 9000, csvSrc)
		r2 := fileRow("2030-01-10", -1500, 7500, csvSrc)
		r3 := fileRow("2030-01-20", -500, 7000, csvSrc)
		rows := []store.DayRow{r1, r2, r3}
		snaps := map[int64][]store.StatementBalance{
			s1.RawSeq: stmtSnaps(s1, r1),
			s2.RawSeq: stmtSnaps(s2, r2, r3),
		}
		gaps, _, chains := statementChains(orderStatements([]store.Statement{s1, s2}), rows, snaps)
		if len(gaps) != 0 {
			t.Fatalf("unexpected gaps: %+v", gaps)
		}
		if breaks := checkFileChains(chains, rows, nil, snaps); len(breaks) != 0 {
			t.Fatalf("same-day split failed: %+v", breaks)
		}

		// Part-month PDF ends mid-day on Jan 20; full-month PDF has another row later on Jan 20.
		part := makeStmt(accID, 1, "2030-01-01", "2030-01-20", 40000, 50000, true)
		full := makeStmt(accID, 2, "2030-01-01", "2030-01-31", 40000, 49200, true)
		p1 := fileRow("2030-01-03", 12000, 52000, pdfSrc)
		p2 := fileRow("2030-01-20", -2000, 50000, pdfSrc)
		p3 := fileRow("2030-01-20", -300, 49700, pdfSrc)
		p4 := fileRow("2030-01-28", -500, 49200, pdfSrc)
		pdfRows := []store.DayRow{p1, p2, p3, p4}
		pdfSnaps := map[int64][]store.StatementBalance{
			part.RawSeq: stmtSnaps(part, p1, p2),
			full.RawSeq: stmtSnaps(full, p1, p2, p3, p4),
		}
		_, _, pdfChains := statementChains(orderStatements([]store.Statement{part, full}), pdfRows, pdfSnaps)
		if breaks := checkFileChains(pdfChains, pdfRows, nil, pdfSnaps); len(breaks) != 0 {
			t.Fatalf("mid-day part-month cutoff failed: %+v", breaks)
		}
	})

	t.Run("same-day non-monotonic fragments resolve terminal balance in all orders", func(t *testing.T) {
		// 100 -> 200 -> 150 -> 50 split across three same-day CSVs, followed by 50 -> 20 next day.
		f1 := makeStmt(accID, 1, "2030-01-10", "2030-01-10", 100, 200, false)
		f2 := makeStmt(accID, 2, "2030-01-10", "2030-01-10", 200, 150, false)
		f3 := makeStmt(accID, 3, "2030-01-10", "2030-01-10", 150, 50, false)
		next := makeStmt(accID, 4, "2030-01-11", "2030-01-11", 50, 20, false)
		r1 := fileRow("2030-01-10", 100, 200, csvSrc)
		r2 := fileRow("2030-01-10", -50, 150, csvSrc)
		r3 := fileRow("2030-01-10", -100, 50, csvSrc)
		r4 := fileRow("2030-01-11", -30, 20, csvSrc)
		rows := []store.DayRow{r1, r2, r3, r4}

		perms := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
		base := []store.Statement{f1, f2, f3}
		baseRows := []store.DayRow{r1, r2, r3}
		for _, p := range perms {
			s := make([]store.Statement, 0, 4)
			snaps := make(map[int64][]store.StatementBalance, 4)
			for i, idx := range p {
				st := base[idx]
				st.RawSeq = int64(i + 1)
				s = append(s, st)
				snaps[st.RawSeq] = stmtSnaps(st, baseRows[idx])
			}
			n := next
			n.RawSeq = 4
			s = append(s, n)
			snaps[n.RawSeq] = stmtSnaps(n, r4)

			gaps, through, chains := statementChains(orderStatements(s), rows, snaps)
			if len(gaps) != 0 {
				t.Fatalf("perm %v produced spurious gaps: %+v", p, gaps)
			}
			if !through.Equal(day("2030-01-11")) {
				t.Fatalf("perm %v through = %s, want 2030-01-11", p, through.Format(time.DateOnly))
			}
			if breaks := checkFileChains(chains, rows, nil, snaps); len(breaks) != 0 {
				t.Fatalf("perm %v produced breaks: %+v", p, breaks)
			}
		}

		// Decreasing fragments (200->100->50->20) between prior day (500->200) and next day (20->0).
		prev := makeStmt(accID, 1, "2030-01-09", "2030-01-09", 500, 200, false)
		d1 := makeStmt(accID, 2, "2030-01-10", "2030-01-10", 200, 100, false)
		d2 := makeStmt(accID, 3, "2030-01-10", "2030-01-10", 100, 50, false)
		d3 := makeStmt(accID, 4, "2030-01-10", "2030-01-10", 50, 20, false)
		after := makeStmt(accID, 5, "2030-01-11", "2030-01-11", 20, 0, false)
		dr0 := fileRow("2030-01-09", -300, 200, csvSrc)
		dr1 := fileRow("2030-01-10", -100, 100, csvSrc)
		dr2 := fileRow("2030-01-10", -50, 50, csvSrc)
		dr3 := fileRow("2030-01-10", -30, 20, csvSrc)
		dr4 := fileRow("2030-01-11", -20, 0, csvSrc)
		dRows := []store.DayRow{dr0, dr1, dr2, dr3, dr4}
		dSnaps := map[int64][]store.StatementBalance{
			prev.RawSeq:  stmtSnaps(prev, dr0),
			d1.RawSeq:    stmtSnaps(d1, dr1),
			d2.RawSeq:    stmtSnaps(d2, dr2),
			d3.RawSeq:    stmtSnaps(d3, dr3),
			after.RawSeq: stmtSnaps(after, dr4),
		}
		gaps, _, chains := statementChains(orderStatements([]store.Statement{after, d3, prev, d1, d2}), dRows, dSnaps)
		if len(gaps) != 0 {
			t.Fatalf("decreasing fragments produced gaps: %+v", gaps)
		}
		if breaks := checkFileChains(chains, dRows, nil, dSnaps); len(breaks) != 0 {
			t.Fatalf("decreasing fragments produced breaks: %+v", breaks)
		}

		// Multi-day statement ending at 100 on Jan 10 (both with a morning row on Jan 10 and
		// as an exact-period part-month ending before Jan 10's rows) followed by 100->200->150->50
		// on Jan 10 and 50->20 on Jan 11.
		m0 := makeStmt(accID, 10, "2030-01-08", "2030-01-10", 500, 100, false)
		mr0 := fileRow("2030-01-08", -300, 200, csvSrc)
		mr1 := fileRow("2030-01-10", -100, 100, csvSrc)
		mRows := []store.DayRow{mr0, mr1, r1, r2, r3, r4}
		mSnaps := map[int64][]store.StatementBalance{
			m0.RawSeq:   stmtSnaps(m0, mr0, mr1),
			f1.RawSeq:   stmtSnaps(f1, r1),
			f2.RawSeq:   stmtSnaps(f2, r2),
			f3.RawSeq:   stmtSnaps(f3, r3),
			next.RawSeq: stmtSnaps(next, r4),
		}
		gaps, _, chains = statementChains(orderStatements([]store.Statement{f3, next, f1, m0, f2}), mRows, mSnaps)
		if len(gaps) != 0 {
			t.Fatalf("multi-day + same-day fragments produced gaps: %+v", gaps)
		}
		if breaks := checkFileChains(chains, mRows, nil, mSnaps); len(breaks) != 0 {
			t.Fatalf("multi-day + same-day fragments produced breaks: %+v", breaks)
		}

		mExact := makeStmt(accID, 11, "2030-01-08", "2030-01-10", 500, 100, true)
		mrExact := fileRow("2030-01-08", -400, 100, csvSrc)
		mExactRows := []store.DayRow{mrExact, r1, r2, r3, r4}
		mExactSnaps := map[int64][]store.StatementBalance{
			mExact.RawSeq: stmtSnaps(mExact, mrExact),
			f1.RawSeq:     stmtSnaps(f1, r1),
			f2.RawSeq:     stmtSnaps(f2, r2),
			f3.RawSeq:     stmtSnaps(f3, r3),
			next.RawSeq:   stmtSnaps(next, r4),
		}
		gaps, _, chains = statementChains(orderStatements([]store.Statement{f3, next, f1, mExact, f2}), mExactRows, mExactSnaps)
		if len(gaps) != 0 {
			t.Fatalf("exact part-month + same-day fragments produced gaps: %+v", gaps)
		}
		if breaks := checkFileChains(chains, mExactRows, nil, mExactSnaps); len(breaks) != 0 {
			t.Fatalf("exact part-month + same-day fragments produced breaks: %+v", breaks)
		}

		// Same-day cycle fragments (200->100, 100->200) joining next day (200->150).
		c1 := makeStmt(accID, 20, "2030-01-10", "2030-01-10", 200, 100, false)
		c2 := makeStmt(accID, 21, "2030-01-10", "2030-01-10", 100, 200, false)
		c3 := makeStmt(accID, 22, "2030-01-11", "2030-01-11", 200, 150, false)
		cr1 := fileRow("2030-01-10", -100, 100, csvSrc)
		cr2 := fileRow("2030-01-10", 100, 200, csvSrc)
		cr3 := fileRow("2030-01-11", -50, 150, csvSrc)
		cRows := []store.DayRow{cr1, cr2, cr3}
		cSnaps := map[int64][]store.StatementBalance{
			c1.RawSeq: stmtSnaps(c1, cr1),
			c2.RawSeq: stmtSnaps(c2, cr2),
			c3.RawSeq: stmtSnaps(c3, cr3),
		}
		gaps, _, chains = statementChains(orderStatements([]store.Statement{c2, c3, c1}), cRows, cSnaps)
		if len(gaps) != 0 {
			t.Fatalf("split cycle fragments produced gaps: %+v", gaps)
		}
		if breaks := checkFileChains(chains, cRows, nil, cSnaps); len(breaks) != 0 {
			t.Fatalf("split cycle fragments produced breaks: %+v", breaks)
		}
	})

	t.Run("same-day deduplicated subset and partial overlaps resolve terminal balance in all orders", func(t *testing.T) {
		perms3 := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}

		// Full-day 100->150->200 + partial prefix 100->150 + next-day 200->250 in all 6 orders.
		full := makeStmt(accID, 1, "2030-01-10", "2030-01-10", 100, 200, false)
		partPrefix := makeStmt(accID, 2, "2030-01-10", "2030-01-10", 100, 150, false)
		next := makeStmt(accID, 3, "2030-01-11", "2030-01-11", 200, 250, false)
		r1 := fileRow("2030-01-10", 50, 150, csvSrc)
		r2 := fileRow("2030-01-10", 50, 200, csvSrc)
		rNext := fileRow("2030-01-11", 50, 250, csvSrc)
		rows := []store.DayRow{r1, r2, rNext}
		base := []store.Statement{full, partPrefix, next}
		baseRows := [][]store.DayRow{{r1, r2}, {r1}, {rNext}}
		for _, p := range perms3 {
			s := make([]store.Statement, 0, 3)
			snaps := make(map[int64][]store.StatementBalance, 3)
			for i, idx := range p {
				st := base[idx]
				st.RawSeq = int64(i + 1)
				s = append(s, st)
				snaps[st.RawSeq] = stmtSnaps(st, baseRows[idx]...)
			}
			gaps, through, chains := statementChains(orderStatements(s), rows, snaps)
			if len(gaps) != 0 || !through.Equal(day("2030-01-11")) {
				t.Fatalf("prefix subset perm %v: gaps=%+v through=%s", p, gaps, through.Format(time.DateOnly))
			}
			if breaks := checkFileChains(chains, rows, nil, snaps); len(breaks) != 0 {
				t.Fatalf("prefix subset perm %v: breaks=%+v", p, breaks)
			}
		}

		// Full-day 100->150->200 + partial suffix 150->200 + prev 50->100 + next 200->250 in all orders.
		prev := makeStmt(accID, 10, "2030-01-09", "2030-01-09", 50, 100, false)
		partSuffix := makeStmt(accID, 11, "2030-01-10", "2030-01-10", 150, 200, false)
		rPrev := fileRow("2030-01-09", 50, 100, csvSrc)
		sufRows := []store.DayRow{rPrev, r1, r2, rNext}
		sufBase := []store.Statement{full, partSuffix, next}
		sufBaseRows := [][]store.DayRow{{r1, r2}, {r2}, {rNext}}
		for _, p := range perms3 {
			s := make([]store.Statement, 0, 4)
			snaps := make(map[int64][]store.StatementBalance, 4)
			pr := prev
			pr.RawSeq = 1
			s = append(s, pr)
			snaps[pr.RawSeq] = stmtSnaps(pr, rPrev)
			for i, idx := range p {
				st := sufBase[idx]
				st.RawSeq = int64(i + 2)
				s = append(s, st)
				snaps[st.RawSeq] = stmtSnaps(st, sufBaseRows[idx]...)
			}
			gaps, through, chains := statementChains(orderStatements(s), sufRows, snaps)
			if len(gaps) != 0 || !through.Equal(day("2030-01-11")) {
				t.Fatalf("suffix subset perm %v: gaps=%+v through=%s", p, gaps, through.Format(time.DateOnly))
			}
			if breaks := checkFileChains(chains, sufRows, nil, snaps); len(breaks) != 0 {
				t.Fatalf("suffix subset perm %v: breaks=%+v", p, breaks)
			}
		}

		// Decreasing full-day 200->150->100 + partial suffix 150->100 + prev 300->200 + next 100->50.
		dPrev := makeStmt(accID, 1, "2030-01-09", "2030-01-09", 300, 200, false)
		dFull := makeStmt(accID, 2, "2030-01-10", "2030-01-10", 200, 100, false)
		dSuf := makeStmt(accID, 3, "2030-01-10", "2030-01-10", 150, 100, false)
		dNext := makeStmt(accID, 4, "2030-01-11", "2030-01-11", 100, 50, false)
		drPrev := fileRow("2030-01-09", -100, 200, csvSrc)
		dr1 := fileRow("2030-01-10", -50, 150, csvSrc)
		dr2 := fileRow("2030-01-10", -50, 100, csvSrc)
		drNext := fileRow("2030-01-11", -50, 50, csvSrc)
		decRows := []store.DayRow{drPrev, dr1, dr2, drNext}
		decSnaps := map[int64][]store.StatementBalance{
			dPrev.RawSeq: stmtSnaps(dPrev, drPrev),
			dFull.RawSeq: stmtSnaps(dFull, dr1, dr2),
			dSuf.RawSeq:  stmtSnaps(dSuf, dr2),
			dNext.RawSeq: stmtSnaps(dNext, drNext),
		}
		gaps, through, chains := statementChains(orderStatements([]store.Statement{dSuf, dNext, dFull, dPrev}), decRows, decSnaps)
		if len(gaps) != 0 || !through.Equal(day("2030-01-11")) {
			t.Fatalf("decreasing suffix subset: gaps=%+v through=%s", gaps, through.Format(time.DateOnly))
		}
		if breaks := checkFileChains(chains, decRows, nil, decSnaps); len(breaks) != 0 {
			t.Fatalf("decreasing suffix subset: breaks=%+v", breaks)
		}

		// Two overlapping partials (100->150->180 and 150->180->200) + next-day 200->250.
		ovA := makeStmt(accID, 1, "2030-01-10", "2030-01-10", 100, 180, false)
		ovB := makeStmt(accID, 2, "2030-01-10", "2030-01-10", 150, 200, false)
		ovNext := makeStmt(accID, 3, "2030-01-11", "2030-01-11", 200, 250, false)
		or1 := fileRow("2030-01-10", 50, 150, csvSrc)
		or2 := fileRow("2030-01-10", 30, 180, csvSrc)
		or3 := fileRow("2030-01-10", 20, 200, csvSrc)
		ovRows := []store.DayRow{or1, or2, or3, rNext}
		ovSnaps := map[int64][]store.StatementBalance{
			ovA.RawSeq:    stmtSnaps(ovA, or1, or2),
			ovB.RawSeq:    stmtSnaps(ovB, or2, or3),
			ovNext.RawSeq: stmtSnaps(ovNext, rNext),
		}
		gaps, through, chains = statementChains(orderStatements([]store.Statement{ovB, ovNext, ovA}), ovRows, ovSnaps)
		if len(gaps) != 0 || !through.Equal(day("2030-01-11")) {
			t.Fatalf("overlapping partials: gaps=%+v through=%s", gaps, through.Format(time.DateOnly))
		}
		if breaks := checkFileChains(chains, ovRows, nil, ovSnaps); len(breaks) != 0 {
			t.Fatalf("overlapping partials: breaks=%+v", breaks)
		}

		// Full-day round trip 100->150->100 + partial prefix 100->150 + next-day 100->80.
		rtFull := makeStmt(accID, 1, "2030-01-10", "2030-01-10", 100, 100, false)
		rtPart := makeStmt(accID, 2, "2030-01-10", "2030-01-10", 100, 150, false)
		rtNext := makeStmt(accID, 3, "2030-01-11", "2030-01-11", 100, 80, false)
		rtr1 := fileRow("2030-01-10", 50, 150, csvSrc)
		rtr2 := fileRow("2030-01-10", -50, 100, csvSrc)
		rtrNext := fileRow("2030-01-11", -20, 80, csvSrc)
		rtRows := []store.DayRow{rtr1, rtr2, rtrNext}
		rtSnaps := map[int64][]store.StatementBalance{
			rtFull.RawSeq: stmtSnaps(rtFull, rtr1, rtr2),
			rtPart.RawSeq: stmtSnaps(rtPart, rtr1),
			rtNext.RawSeq: stmtSnaps(rtNext, rtrNext),
		}
		gaps, through, chains = statementChains(orderStatements([]store.Statement{rtPart, rtNext, rtFull}), rtRows, rtSnaps)
		if len(gaps) != 0 || !through.Equal(day("2030-01-11")) {
			t.Fatalf("round-trip subset: gaps=%+v through=%s", gaps, through.Format(time.DateOnly))
		}
		if breaks := checkFileChains(chains, rtRows, nil, rtSnaps); len(breaks) != 0 {
			t.Fatalf("round-trip subset: breaks=%+v", breaks)
		}

		// Multi-day statement ending on Jan 10 (200->100) + same-day full (100->150->200) + partial (100->150)
		// forms a circuit across Jan 10's rows (200->100->150->200) and must still close at 200.
		mc0 := makeStmt(accID, 1, "2030-01-08", "2030-01-10", 500, 100, false)
		mcFull := makeStmt(accID, 2, "2030-01-10", "2030-01-10", 100, 200, false)
		mcPart := makeStmt(accID, 3, "2030-01-10", "2030-01-10", 100, 150, false)
		mcNext := makeStmt(accID, 4, "2030-01-11", "2030-01-11", 200, 250, false)
		mcr0 := fileRow("2030-01-08", -300, 200, csvSrc)
		mcr1 := fileRow("2030-01-10", -100, 100, csvSrc)
		mcRows := []store.DayRow{mcr0, mcr1, r1, r2, rNext}
		mcSnaps := map[int64][]store.StatementBalance{
			mc0.RawSeq:    stmtSnaps(mc0, mcr0, mcr1),
			mcFull.RawSeq: stmtSnaps(mcFull, r1, r2),
			mcPart.RawSeq: stmtSnaps(mcPart, r1),
			mcNext.RawSeq: stmtSnaps(mcNext, rNext),
		}
		gaps, through, chains = statementChains(orderStatements([]store.Statement{mcPart, mcNext, mc0, mcFull}), mcRows, mcSnaps)
		if len(gaps) != 0 || !through.Equal(day("2030-01-11")) {
			t.Fatalf("multi-day circuit boundary subset: gaps=%+v through=%s", gaps, through.Format(time.DateOnly))
		}
		if breaks := checkFileChains(chains, mcRows, nil, mcSnaps); len(breaks) != 0 {
			t.Fatalf("multi-day circuit boundary subset: breaks=%+v", breaks)
		}
	})

	t.Run("duplicated same-format balanced cycle fails in both orders while valid cycles pass", func(t *testing.T) {
		// Duplicated 10000->13000->10000 pair (edited descriptions create four live rows).
		s1 := makeStmt(accID, 1, "2030-01-05", "2030-01-05", 10000, 10000, false)
		s2 := makeStmt(accID, 2, "2030-01-05", "2030-01-05", 10000, 10000, false)
		cr := fileRow("2030-01-05", 3000, 13000, csvSrc)
		db := fileRow("2030-01-05", -3000, 10000, csvSrc)
		dupRows := []store.DayRow{cr, db, cr, db}
		snapsA := map[int64][]store.StatementBalance{
			s1.RawSeq: stmtSnaps(s1, cr, db),
			s2.RawSeq: stmtSnaps(s2, cr, db),
		}
		_, _, chainsA := statementChains(orderStatements([]store.Statement{s1, s2}), dupRows, snapsA)
		breaksA := checkFileChains(chainsA, dupRows, nil, snapsA)

		s1b, s2b := s1, s2
		s1b.RawSeq, s2b.RawSeq = 2, 1
		snapsB := map[int64][]store.StatementBalance{
			s1b.RawSeq: stmtSnaps(s1b, cr, db),
			s2b.RawSeq: stmtSnaps(s2b, cr, db),
		}
		_, _, chainsB := statementChains(orderStatements([]store.Statement{s2b, s1b}), dupRows, snapsB)
		breaksB := checkFileChains(chainsB, dupRows, nil, snapsB)

		if len(breaksA) != 1 || !breaksA[0].date.Equal(day("2030-01-05")) || breaksA[0].diff != 0 {
			t.Fatalf("duplicated balanced cycle breaksA = %+v, want [{2030-01-05 0}]", breaksA)
		}
		if !slices.Equal(breaksA, breaksB) {
			t.Fatalf("order mismatch: %+v vs %+v", breaksA, breaksB)
		}

		// Two disjoint same-day round trips (morning 10000->13000->10000, afternoon 10000->12000->10000)
		// plus next day 10000->9500 have four distinct transactions and must pass in both orders.
		cr2 := fileRow("2030-01-05", 2000, 12000, csvSrc)
		db2 := fileRow("2030-01-05", -2000, 10000, csvSrc)
		nextRt := makeStmt(accID, 3, "2030-01-06", "2030-01-06", 10000, 9500, false)
		nextRtRow := fileRow("2030-01-06", -500, 9500, csvSrc)
		disjointRows := []store.DayRow{cr, db, cr2, db2, nextRtRow}
		for _, order := range [][]store.Statement{{s1, s2, nextRt}, {s2, s1, nextRt}} {
			snapsDisjoint := map[int64][]store.StatementBalance{
				s1.RawSeq:     stmtSnaps(s1, cr, db),
				s2.RawSeq:     stmtSnaps(s2, cr2, db2),
				nextRt.RawSeq: stmtSnaps(nextRt, nextRtRow),
			}
			gaps, through, ch := statementChains(orderStatements(order), disjointRows, snapsDisjoint)
			if len(gaps) != 0 || !through.Equal(day("2030-01-06")) {
				t.Fatalf("disjoint round trips produced gaps=%+v through=%s", gaps, through.Format(time.DateOnly))
			}
			if breaks := checkFileChains(ch, disjointRows, nil, snapsDisjoint); len(breaks) != 0 {
				t.Fatalf("disjoint round trips failed: %+v", breaks)
			}
		}

		// Amount-changed balanced cycle inside overlapping multi-day statements (interior day)
		// fails in both orders.
		mOrig := makeStmt(accID, 1, "2030-01-03", "2030-01-10", 10000, 9500, false)
		mEdit := makeStmt(accID, 2, "2030-01-03", "2030-01-10", 10000, 9500, false)
		mrStart := fileRow("2030-01-03", 0, 10000, csvSrc)
		mrEnd := fileRow("2030-01-10", -500, 9500, csvSrc)
		mCycleRows := []store.DayRow{mrStart, cr, db, cr2, db2, mrEnd}
		mCycleSnaps := map[int64][]store.StatementBalance{
			mOrig.RawSeq: stmtSnaps(mOrig, mrStart, cr, db, mrEnd),
			mEdit.RawSeq: stmtSnaps(mEdit, mrStart, cr2, db2, mrEnd),
		}
		_, _, mCycleChains := statementChains(orderStatements([]store.Statement{mOrig, mEdit}), mCycleRows, mCycleSnaps)
		if breaks := checkFileChains(mCycleChains, mCycleRows, nil, mCycleSnaps); len(breaks) != 1 || !breaks[0].date.Equal(day("2030-01-05")) {
			t.Fatalf("multi-day amount-changed cycle breaks = %+v, want [{2030-01-05 0}]", breaks)
		}

		// Amount-changed balanced cycle on overlapping prefix statements (Jan 03..Jan 05) fails.
		pOrig := makeStmt(accID, 1, "2030-01-03", "2030-01-05", 10000, 10000, false)
		pEdit := makeStmt(accID, 2, "2030-01-03", "2030-01-05", 10000, 10000, false)
		pCycleRows := []store.DayRow{mrStart, cr, db, cr2, db2}
		pCycleSnaps := map[int64][]store.StatementBalance{
			pOrig.RawSeq: stmtSnaps(pOrig, mrStart, cr, db),
			pEdit.RawSeq: stmtSnaps(pEdit, mrStart, cr2, db2),
		}
		_, _, pCycleChains := statementChains(orderStatements([]store.Statement{pOrig, pEdit}), pCycleRows, pCycleSnaps)
		if breaks := checkFileChains(pCycleChains, pCycleRows, nil, pCycleSnaps); len(breaks) != 1 || !breaks[0].date.Equal(day("2030-01-05")) {
			t.Fatalf("prefix-overlap amount-changed cycle breaks = %+v, want [{2030-01-05 0}]", breaks)
		}

		// Embedded corrected balanced cycle on a non-zero-net day (10000->9000->12000->9000),
		// both description-edited (same amounts) and amount-edited (diverging after shared 10000->9000).
		e1 := makeStmt(accID, 1, "2030-01-05", "2030-01-05", 10000, 9000, false)
		e2 := makeStmt(accID, 2, "2030-01-05", "2030-01-05", 10000, 9000, false)
		er0 := fileRow("2030-01-05", -1000, 9000, csvSrc)
		er1 := fileRow("2030-01-05", 3000, 12000, csvSrc)
		er2 := fileRow("2030-01-05", -3000, 9000, csvSrc)
		er1b := fileRow("2030-01-05", 2000, 11000, csvSrc)
		er2b := fileRow("2030-01-05", -2000, 9000, csvSrc)
		eRowsDesc := []store.DayRow{er0, er1, er2, er1, er2}
		eSnaps := map[int64][]store.StatementBalance{
			e1.RawSeq: stmtSnaps(e1, er0, er1, er2),
			e2.RawSeq: stmtSnaps(e2, er0, er1, er2),
		}
		_, _, eChains := statementChains(orderStatements([]store.Statement{e1, e2}), eRowsDesc, eSnaps)
		if breaks := checkFileChains(eChains, eRowsDesc, nil, eSnaps); len(breaks) != 1 || !breaks[0].date.Equal(day("2030-01-05")) {
			t.Fatalf("embedded corrected cycle breaks = %+v, want [{2030-01-05 0}]", breaks)
		}
		eRowsAmt := []store.DayRow{er0, er1, er2, er1b, er2b}
		eSnapsAmt := map[int64][]store.StatementBalance{
			e1.RawSeq: stmtSnaps(e1, er0, er1, er2),
			e2.RawSeq: stmtSnaps(e2, er0, er1b, er2b),
		}
		_, _, eChainsAmt := statementChains(orderStatements([]store.Statement{e1, e2}), eRowsAmt, eSnapsAmt)
		if breaks := checkFileChains(eChainsAmt, eRowsAmt, nil, eSnapsAmt); len(breaks) != 1 || !breaks[0].date.Equal(day("2030-01-05")) {
			t.Fatalf("embedded amount-edited cycle breaks = %+v, want [{2030-01-05 0}]", breaks)
		}

		// Controls: single statement with repeated balanced cycle passes.
		single := makeStmt(accID, 1, "2030-01-05", "2030-01-05", 10000, 10000, false)
		singleSnaps := map[int64][]store.StatementBalance{
			single.RawSeq: stmtSnaps(single, cr, db, cr, db),
		}
		_, _, singleChains := statementChains(orderStatements([]store.Statement{single}), dupRows, singleSnaps)
		if breaks := checkFileChains(singleChains, dupRows, nil, singleSnaps); len(breaks) != 0 {
			t.Fatalf("legitimate single-statement repeated cycle failed: %+v", breaks)
		}

		// Control: identical overlapping CSVs deduplicate to 2 live rows and pass.
		dedupRows := []store.DayRow{cr, db}
		_, _, dedupChains := statementChains(orderStatements([]store.Statement{s1, s2}), dedupRows, snapsA)
		if breaks := checkFileChains(dedupChains, dedupRows, nil, snapsA); len(breaks) != 0 {
			t.Fatalf("identical deduplicated balanced cycle failed: %+v", breaks)
		}

		// Control: part-month ending mid-day + full-month adding an afternoon balanced cycle pass.
		part := makeStmt(accID, 1, "2030-01-01", "2030-01-20", 40000, 50000, true)
		full := makeStmt(accID, 2, "2030-01-01", "2030-01-31", 40000, 49500, true)
		q1 := fileRow("2030-01-03", 12000, 52000, pdfSrc)
		q2 := fileRow("2030-01-20", -2000, 50000, pdfSrc)
		q3 := fileRow("2030-01-20", 3000, 53000, pdfSrc)
		q4 := fileRow("2030-01-20", -3000, 50000, pdfSrc)
		q5 := fileRow("2030-01-28", -500, 49500, pdfSrc)
		qRows := []store.DayRow{q1, q2, q3, q4, q5}
		qSnaps := map[int64][]store.StatementBalance{
			part.RawSeq: stmtSnaps(part, q1, q2),
			full.RawSeq: stmtSnaps(full, q1, q2, q3, q4, q5),
		}
		_, _, qChains := statementChains(orderStatements([]store.Statement{part, full}), qRows, qSnaps)
		if breaks := checkFileChains(qChains, qRows, nil, qSnaps); len(breaks) != 0 {
			t.Fatalf("part-month + full-month afternoon cycle failed: %+v", breaks)
		}

		// Control: 3-fragment zigzag (100->200, 200->100, 100->200) passes.
		z1 := makeStmt(accID, 1, "2030-01-05", "2030-01-05", 100, 200, false)
		z2 := makeStmt(accID, 2, "2030-01-05", "2030-01-05", 200, 100, false)
		z3 := makeStmt(accID, 3, "2030-01-05", "2030-01-05", 100, 200, false)
		zr1 := fileRow("2030-01-05", 100, 200, csvSrc)
		zr2 := fileRow("2030-01-05", -100, 100, csvSrc)
		zr3 := fileRow("2030-01-05", 100, 200, csvSrc)
		zRows := []store.DayRow{zr1, zr2, zr3}
		zSnaps := map[int64][]store.StatementBalance{
			z1.RawSeq: stmtSnaps(z1, zr1),
			z2.RawSeq: stmtSnaps(z2, zr2),
			z3.RawSeq: stmtSnaps(z3, zr3),
		}
		_, _, zChains := statementChains(orderStatements([]store.Statement{z3, z1, z2}), zRows, zSnaps)
		if breaks := checkFileChains(zChains, zRows, nil, zSnaps); len(breaks) != 0 {
			t.Fatalf("3-fragment zigzag failed: %+v", breaks)
		}
	})

	t.Run("conflicting empty PDFs fail and clean empty PDF passes", func(t *testing.T) {
		e1 := makeStmt(accID, 1, "2030-02-01", "2030-02-28", 50000, 50000, true)
		e2 := makeStmt(accID, 2, "2030-02-01", "2030-02-28", 51000, 51000, true)
		_, _, cleanChains := statementChains(orderStatements([]store.Statement{e1}), nil, nil)
		if breaks := checkFileChains(cleanChains, nil, nil, nil); len(breaks) != 0 {
			t.Fatalf("clean empty PDF failed: %+v", breaks)
		}
		_, _, conflictChains := statementChains(orderStatements([]store.Statement{e1, e2}), nil, nil)
		breaks := checkFileChains(conflictChains, nil, nil, nil)
		if len(breaks) != 1 || !breaks[0].date.Equal(day("2030-02-01")) || breaks[0].diff != 1000 {
			t.Fatalf("conflicting empty PDFs: %+v", breaks)
		}
	})

	t.Run("ended_on mid-statement skips post-end closing check and post-end rows", func(t *testing.T) {
		s := makeStmt(accID, 1, "2030-01-01", "2030-01-31", 100000, 344151, true)
		end := day("2030-01-08")
		rows := []store.DayRow{fileRow("2030-01-02", -1250, 98750, pdfSrc)}
		_, _, chains := statementChains(orderStatements([]store.Statement{s}), rows, nil)
		if breaks := checkFileChains(chains, rows, &end, nil); len(breaks) != 0 {
			t.Fatalf("mid-statement ended_on failed: %+v", breaks)
		}
		// Ended before the first row of the statement (zero rows on or before end).
		earlyEnd := day("2030-01-01")
		if breaks := checkFileChains(chains, nil, &earlyEnd, nil); len(breaks) != 0 {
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
		_, _, chains := statementChains(orderStatements([]store.Statement{s1, s2}), rows, nil)
		breaks := checkFileChains(chains, rows, nil, nil)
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
		snaps := map[int64][]store.StatementBalance{s.RawSeq: stmtSnaps(s, rows...)}
		_, _, chains := statementChains(orderStatements([]store.Statement{s}), rows, snaps)
		if breaks := checkFileChains(chains, rows, nil, snaps); len(breaks) != 0 {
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

		breaks := checkFileChains(chains, withDup, nil, snaps)
		if len(breaks) == 0 || breaks[0].date.Before(dup.TxnDate) {
			rt.Fatalf("duplicated row on %s was not flagged: breaks=%+v", dup.TxnDate.Format(time.DateOnly), breaks)
		}
	})
}

func TestPropertySameDayFragmentsAndDuplicatedCycles(t *testing.T) {
	accID := uuid.MustParse("11111111-1111-5111-8111-111111111111")
	prevDay := time.Date(2030, time.January, 9, 0, 0, 0, 0, time.UTC)
	midDay := time.Date(2030, time.January, 10, 0, 0, 0, 0, time.UTC)
	nextDay := time.Date(2030, time.January, 11, 0, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		open0 := rapid.Int64Range(-100_000, 100_000).Draw(rt, "open0")
		prevAmt := rapid.Int64Range(-10_000, 10_000).Draw(rt, "prevAmt")
		if prevAmt == 0 {
			prevAmt = 500
		}
		bal := open0 + prevAmt
		prevRow := store.DayRow{
			TxnDate:     prevDay,
			AmountMinor: prevAmt,
			Source:      "import:manual-csv",
			Content:     json.RawMessage(fmt.Sprintf(`{"balance":%d}`, bal)),
		}
		prevStmt := store.Statement{
			AccountID: accID, RawSeq: 1, FirstDate: prevDay, LastDate: prevDay,
			OpeningMinor: open0, ClosingMinor: bal,
		}

		// Build 2..5 non-zero same-day fragments with arbitrary up/down steps.
		nFrags := rapid.IntRange(2, 5).Draw(rt, "nFrags")
		frags := make([]store.Statement, 0, nFrags)
		fragRows := make([]store.DayRow, 0, nFrags)
		for i := range nFrags {
			amt := rapid.Int64Range(-10_000, 10_000).Draw(rt, "fragAmt")
			if amt == 0 {
				amt = 100
			}
			fOpen := bal
			bal += amt
			row := store.DayRow{
				TxnDate:     midDay,
				AmountMinor: amt,
				Source:      "import:manual-csv",
				Content:     json.RawMessage(fmt.Sprintf(`{"balance":%d}`, bal)),
			}
			fragRows = append(fragRows, row)
			frags = append(frags, store.Statement{
				AccountID: accID, RawSeq: int64(i + 2), FirstDate: midDay, LastDate: midDay,
				OpeningMinor: fOpen, ClosingMinor: bal,
			})
		}

		nextAmt := rapid.Int64Range(-10_000, 10_000).Draw(rt, "nextAmt")
		if nextAmt == 0 {
			nextAmt = -200
		}
		nextOpen := bal
		bal += nextAmt
		nextRow := store.DayRow{
			TxnDate:     nextDay,
			AmountMinor: nextAmt,
			Source:      "import:manual-csv",
			Content:     json.RawMessage(fmt.Sprintf(`{"balance":%d}`, bal)),
		}
		nextStmt := store.Statement{
			AccountID: accID, RawSeq: int64(nFrags + 2), FirstDate: nextDay, LastDate: nextDay,
			OpeningMinor: nextOpen, ClosingMinor: bal,
		}

		allStmts := make([]store.Statement, 0, nFrags+2)
		allStmts = append(allStmts, prevStmt)
		allStmts = append(allStmts, frags...)
		allStmts = append(allStmts, nextStmt)
		allStmts = rapid.Permutation(allStmts).Draw(rt, "stmtPerm")
		snaps := make(map[int64][]store.StatementBalance, len(allStmts))
		snaps[prevStmt.RawSeq] = stmtSnaps(prevStmt, prevRow)
		for i, f := range frags {
			snaps[f.RawSeq] = stmtSnaps(f, fragRows[i])
		}
		snaps[nextStmt.RawSeq] = stmtSnaps(nextStmt, nextRow)

		rows := make([]store.DayRow, 0, nFrags+2)
		rows = append(rows, prevRow)
		rows = append(rows, fragRows...)
		rows = append(rows, nextRow)

		gaps, through, chains := statementChains(orderStatements(allStmts), rows, snaps)
		if len(gaps) != 0 || !through.Equal(nextDay) {
			rt.Fatalf("same-day fragments produced gaps=%+v through=%s", gaps, through.Format(time.DateOnly))
		}
		if breaks := checkFileChains(chains, rows, nil, snaps); len(breaks) != 0 {
			rt.Fatalf("same-day fragments failed checkFileChains: %+v", breaks)
		}

		// Adding a full-day statement covering all midDay fragments (so each fragment is a
		// deduplicated subset) must still reconcile with zero gaps and zero breaks.
		fullMid := store.Statement{
			AccountID: accID, RawSeq: int64(nFrags + 3), FirstDate: midDay, LastDate: midDay,
			OpeningMinor: prevStmt.ClosingMinor, ClosingMinor: nextStmt.OpeningMinor,
		}
		subIdx := rapid.IntRange(0, nFrags-1).Draw(rt, "subIdx")
		subStmts := rapid.Permutation([]store.Statement{prevStmt, fullMid, frags[subIdx], nextStmt}).Draw(rt, "subPerm")
		subSnaps := map[int64][]store.StatementBalance{
			prevStmt.RawSeq:      stmtSnaps(prevStmt, prevRow),
			fullMid.RawSeq:       stmtSnaps(fullMid, fragRows...),
			frags[subIdx].RawSeq: stmtSnaps(frags[subIdx], fragRows[subIdx]),
			nextStmt.RawSeq:      stmtSnaps(nextStmt, nextRow),
		}
		subGaps, subThrough, subChains := statementChains(orderStatements(subStmts), rows, subSnaps)
		if len(subGaps) != 0 || !subThrough.Equal(nextDay) {
			rt.Fatalf("same-day subset produced gaps=%+v through=%s", subGaps, subThrough.Format(time.DateOnly))
		}
		if breaks := checkFileChains(subChains, rows, nil, subSnaps); len(breaks) != 0 {
			rt.Fatalf("same-day subset failed checkFileChains: %+v", breaks)
		}

		// Two disjoint same-day round trips revisiting open0 with distinct amounts must pass.
		cycAmt := rapid.Int64Range(1, 50_000).Draw(rt, "cycAmt")
		otherDelta := rapid.Int64Range(1, 50_000).Draw(rt, "otherDelta")
		otherAmt := cycAmt + otherDelta
		cOpen := open0
		c1 := store.DayRow{TxnDate: midDay, AmountMinor: cycAmt, Source: "import:manual-csv",
			Content: json.RawMessage(fmt.Sprintf(`{"balance":%d}`, cOpen+cycAmt))}
		c2 := store.DayRow{TxnDate: midDay, AmountMinor: -cycAmt, Source: "import:manual-csv",
			Content: json.RawMessage(fmt.Sprintf(`{"balance":%d}`, cOpen))}
		c3 := store.DayRow{TxnDate: midDay, AmountMinor: otherAmt, Source: "import:manual-csv",
			Content: json.RawMessage(fmt.Sprintf(`{"balance":%d}`, cOpen+otherAmt))}
		c4 := store.DayRow{TxnDate: midDay, AmountMinor: -otherAmt, Source: "import:manual-csv",
			Content: json.RawMessage(fmt.Sprintf(`{"balance":%d}`, cOpen))}
		cs1 := store.Statement{AccountID: accID, RawSeq: 100, FirstDate: midDay, LastDate: midDay, OpeningMinor: cOpen, ClosingMinor: cOpen}
		cs2 := store.Statement{AccountID: accID, RawSeq: 101, FirstDate: midDay, LastDate: midDay, OpeningMinor: cOpen, ClosingMinor: cOpen}
		disjointRows := []store.DayRow{c1, c2, c3, c4}
		disjointSnaps := map[int64][]store.StatementBalance{
			cs1.RawSeq: stmtSnaps(cs1, c1, c2),
			cs2.RawSeq: stmtSnaps(cs2, c3, c4),
		}
		_, _, disjointChains := statementChains(orderStatements([]store.Statement{cs1, cs2}), disjointRows, disjointSnaps)
		if breaks := checkFileChains(disjointChains, disjointRows, nil, disjointSnaps); len(breaks) != 0 {
			rt.Fatalf("disjoint round-trip fragments failed: %+v", breaks)
		}

		// Duplicating a same-day balanced cycle across two statements must always flag midDay.
		dupCycRows := []store.DayRow{c1, c2, c1, c2}
		cycSnaps := map[int64][]store.StatementBalance{
			cs1.RawSeq: stmtSnaps(cs1, c1, c2),
			cs2.RawSeq: stmtSnaps(cs2, c1, c2),
		}
		_, _, cycChains := statementChains(orderStatements([]store.Statement{cs1, cs2}), dupCycRows, cycSnaps)
		if breaks := checkFileChains(cycChains, dupCycRows, nil, cycSnaps); len(breaks) != 1 || !breaks[0].date.Equal(midDay) {
			rt.Fatalf("duplicated balanced cycle was not caught: %+v", breaks)
		}
	})
}
