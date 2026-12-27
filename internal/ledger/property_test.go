package ledger

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"pgregory.net/rapid"

	"github.com/rknightion/finstore/internal/store"
)

func formatMinor(n int64, places int) string {
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	whole, frac := n/100, n%100
	switch places {
	case 0:
		if frac == 0 {
			return fmt.Sprintf("%s%d", sign, whole)
		}
	case 1:
		if frac%10 == 0 {
			return fmt.Sprintf("%s%d.%d", sign, whole, frac/10)
		}
	}
	return fmt.Sprintf("%s%d.%02d", sign, whole, frac)
}

func dayRowJSON(afterMinor int64, asString bool) json.RawMessage {
	amt := formatMinor(afterMinor, 2)
	if asString {
		return json.RawMessage(fmt.Sprintf(`{"running_balance":{"amount":%q}}`, amt))
	}
	return json.RawMessage(fmt.Sprintf(`{"running_balance":{"amount":%s}}`, amt))
}

func TestPropertyParseMinorRoundTripAndSignConservation(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.Int64Range(-1_000_000_000_000, 1_000_000_000_000).Draw(rt, "minor")
		places := rapid.IntRange(0, 2).Draw(rt, "places")
		text := formatMinor(n, places)

		got, err := ParseMinor(text)
		if err != nil {
			rt.Fatalf("ParseMinor(%q) unexpected error: %v", text, err)
		}
		if got != n {
			rt.Fatalf("ParseMinor(%q) = %d, want %d", text, got, n)
		}

		// Negation conservation for non-zero positive inputs.
		if n > 0 {
			negGot, err := ParseMinor("-" + text)
			if err != nil || negGot != -got {
				rt.Fatalf("ParseMinor(%q) = (%d, %v), want (%d, nil)", "-"+text, negGot, err, -got)
			}
		}

		// More than two decimal places is always rejected.
		tooMany := fmt.Sprintf("%d.%03d", rapid.Int64Range(0, 10000).Draw(rt, "whole"), rapid.IntRange(0, 999).Draw(rt, "frac3"))
		if _, err := ParseMinor(tooMany); err == nil {
			rt.Fatalf("ParseMinor(%q) accepted 3 decimal places", tooMany)
		}
	})
}

// Running-balance checking conserves balance across days regardless of the order rows arrive
// within a day, and detects balance breaks when a day's running balance diverges from the
// prior day's closing balance plus the day's transaction sum.
func TestPropertyRunningBalanceConservation(t *testing.T) {
	baseDay := time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		opening := rapid.Int64Range(-1_000_000, 1_000_000).Draw(rt, "opening")
		numDays := rapid.IntRange(1, 6).Draw(rt, "numDays")

		bal := opening
		var totalSum int64
		var rows []store.DayRow
		dayOffsets := make([]int, 0, numDays)
		dayRowCounts := make([]int, 0, numDays)
		curDay := baseDay

		for d := range numDays {
			if d > 0 {
				gap := rapid.IntRange(1, 5).Draw(rt, "dayStep")
				curDay = curDay.AddDate(0, 0, gap)
			}
			nTxns := rapid.IntRange(1, 5).Draw(rt, "nTxns")
			dayRows := make([]store.DayRow, 0, nTxns)
			for range nTxns {
				amt := rapid.Int64Range(-50_000, 50_000).Draw(rt, "amount")
				bal += amt
				totalSum += amt
				asString := rapid.Bool().Draw(rt, "asString")
				dayRows = append(dayRows, store.DayRow{
					TxnDate:     curDay,
					AmountMinor: amt,
					Content:     dayRowJSON(bal, asString),
				})
			}
			// Bank APIs return date-only rows in arbitrary order within a day.
			perm := rapid.Permutation(dayRows).Draw(rt, "dayPerm")
			dayOffsets = append(dayOffsets, len(rows))
			dayRowCounts = append(dayRowCounts, len(perm))
			rows = append(rows, perm...)
		}

		days := groupDays(rows)
		failing, newest, closings := checkDays(days)
		if len(failing) != 0 {
			rt.Fatalf("consistent ledger had failing days %v", failing)
		}
		if newest == nil || !newest.Equal(curDay) {
			rt.Fatalf("newest = %v, want %v", newest, curDay)
		}
		wantClosing := opening + totalSum
		if !slices.Contains(closings, wantClosing) {
			rt.Fatalf("closings = %v, want %d (opening %d + sum %d)", closings, wantClosing, opening, totalSum)
		}

		// Corrupting every running balance on a day after day 0 by a non-zero delta must be
		// detected as a failing day because the day no longer reconciles with any reachable prior
		// closing balance.
		if numDays >= 2 {
			targetDay := rapid.IntRange(1, numDays-1).Draw(rt, "corruptDay")
			corruptDelta := rapid.Int64Range(1, 50_000).Draw(rt, "corruptDelta")
			if rapid.Bool().Draw(rt, "negDelta") {
				corruptDelta = -corruptDelta
			}
			corrupted := slices.Clone(rows)
			start := dayOffsets[targetDay]
			end := start + dayRowCounts[targetDay]
			// Shift all balances on targetDay by corruptDelta, and skip the degenerate case where
			// another row on the same day happened to land on a reachable close after shifting.
			_, _, priorClosings := checkDays(days[:targetDay])
			collision := false
			for i := start; i < end; i++ {
				origAfter, ok := runningBalance(corrupted[i].Content)
				if !ok {
					rt.Fatalf("missing running balance in generated row")
				}
				shifted := origAfter + corruptDelta
				for _, pc := range priorClosings {
					if shifted == pc+days[targetDay].sum {
						collision = true
						break
					}
				}
				if collision {
					break
				}
				corrupted[i].Content = dayRowJSON(shifted, false)
			}
			if !collision {
				badFailing, _, _ := checkDays(groupDays(corrupted))
				if len(badFailing) == 0 || !badFailing[0].Equal(days[targetDay].date) {
					rt.Fatalf("corrupted day %s (delta %d) was not flagged as first failure: failing=%v",
						days[targetDay].date.Format(time.DateOnly), corruptDelta, badFailing)
				}
			}
		}
	})
}

func TestCheckDaysAmbiguousOpening(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2030, time.January, d, 0, 0, 0, 0, time.UTC) }
	// Day 1: opening 1100.00, -100 -> 1000, +100 -> 1100 (reachable closings {1000, 1100}).
	// Day 2: -100 -> 1000, +50 -> 1050, +100 -> 1150 (sum +50; reachable {1050, 1150}).
	// Day 3: -50 -> 1100.00 resolves to the higher branch.
	rows := []store.DayRow{
		{TxnDate: day(1), AmountMinor: -10000, Content: dayRowJSON(100000, true)},
		{TxnDate: day(1), AmountMinor: 10000, Content: dayRowJSON(110000, true)},
		{TxnDate: day(2), AmountMinor: -10000, Content: dayRowJSON(100000, true)},
		{TxnDate: day(2), AmountMinor: 5000, Content: dayRowJSON(105000, true)},
		{TxnDate: day(2), AmountMinor: 10000, Content: dayRowJSON(115000, true)},
		{TxnDate: day(3), AmountMinor: -5000, Content: dayRowJSON(110000, true)},
	}
	failing, newest, closings := checkDays(groupDays(rows))
	if len(failing) != 0 {
		t.Fatalf("failing = %v, want none", failing)
	}
	if newest == nil || !newest.Equal(day(3)) {
		t.Fatalf("newest = %v, want %v", newest, day(3))
	}
	if !slices.Equal(closings, []int64{110000}) {
		t.Fatalf("closings = %v, want [110000]", closings)
	}
}

func TestPickClosingDiff(t *testing.T) {
	accepted := int64(500)
	if got := pickClosingDiff([]int64{1000, 1100}, 1100, &accepted); got != 0 {
		t.Fatalf("exact match over accepted: got %d, want 0", got)
	}
	if got := pickClosingDiff([]int64{1000, 1100}, 1500, &accepted); got != 500 {
		t.Fatalf("accepted match over closer diff: got %d, want 500", got)
	}
	if got := pickClosingDiff([]int64{1000, 1100}, 1150, nil); got != 50 {
		t.Fatalf("closest diff: got %d, want 50", got)
	}
	if got := pickClosingDiff([]int64{1000, 1100}, 1050, nil); got != 50 {
		t.Fatalf("tie-break deterministic: got %d, want 50", got)
	}
}

func sortStatements(stmts []store.Statement) []store.Statement {
	out := slices.Clone(stmts)
	slices.SortFunc(out, func(a, b store.Statement) int {
		if c := a.FirstDate.Compare(b.FirstDate); c != 0 {
			return c
		}
		if c := b.LastDate.Compare(a.LastDate); c != 0 {
			return c
		}
		return cmp.Compare(a.RawSeq, b.RawSeq)
	})
	return out
}

// Statement continuity preserves telescoping balance conservation, is idempotent under duplicate
// and overlapping part-statements regardless of import order, and detects both balance breaks
// and exact-period calendar gaps.
func TestPropertyStatementContinuityAndIdempotentOrdering(t *testing.T) {
	accID := uuid.MustParse("11111111-1111-5111-8111-111111111111")
	baseDate := time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		opening := rapid.Int64Range(-1_000_000, 1_000_000).Draw(rt, "opening")
		n := rapid.IntRange(1, 8).Draw(rt, "numStatements")
		exact := rapid.Bool().Draw(rt, "exactPeriod")

		stmts := make([]store.Statement, 0, n)
		curDate := baseDate
		curBal := opening
		var netDelta int64

		for i := range n {
			spanDays := rapid.IntRange(0, 30).Draw(rt, "spanDays")
			first := curDate
			last := first.AddDate(0, 0, spanDays)
			delta := rapid.Int64Range(-100_000, 100_000).Draw(rt, "delta")
			closing := curBal + delta
			stmts = append(stmts, store.Statement{
				AccountID:    accID,
				RawSeq:       int64(i + 1),
				FirstDate:    first,
				LastDate:     last,
				OpeningMinor: curBal,
				ClosingMinor: closing,
				ExactPeriod:  exact,
			})
			curBal = closing
			netDelta += delta
			curDate = last.AddDate(0, 0, 1)
		}

		// Telescoping conservation: final closing minus initial opening equals sum of deltas.
		if got := stmts[len(stmts)-1].ClosingMinor - stmts[0].OpeningMinor; got != netDelta {
			rt.Fatalf("telescoping sum = %d, want %d", got, netDelta)
		}

		gaps, through := continuity(sortStatements(stmts))
		if len(gaps) != 0 {
			rt.Fatalf("contiguous chain produced gaps: %+v", gaps)
		}
		wantLast := stmts[len(stmts)-1].LastDate
		if !through.Equal(wantLast) {
			rt.Fatalf("through = %s, want %s", through.Format(time.DateOnly), wantLast.Format(time.DateOnly))
		}

		// Order independence + idempotency under duplicate and sub-period overlapping statements.
		reordered := slices.Clone(stmts)
		seqPerm := rapid.Permutation(slices.Clone([]int64{10, 20, 30, 40, 50, 60, 70, 80}[:n])).Draw(rt, "seqPerm")
		for i := range reordered {
			reordered[i].RawSeq = seqPerm[i]
		}
		dupIdx := rapid.IntRange(0, n-1).Draw(rt, "dupIdx")
		dup := reordered[dupIdx]
		dup.RawSeq = 999
		reordered = append(reordered, dup)
		if reordered[dupIdx].LastDate.After(reordered[dupIdx].FirstDate) {
			part := reordered[dupIdx]
			part.LastDate = part.FirstDate
			part.RawSeq = 1000
			reordered = append(reordered, part)
		}
		reordered = rapid.Permutation(reordered).Draw(rt, "stmtPerm")
		dupGaps, dupThrough := continuity(sortStatements(reordered))
		if len(dupGaps) != 0 || !dupThrough.Equal(wantLast) {
			rt.Fatalf("idempotent duplicate/overlap failed: gaps=%+v through=%s want=%s",
				dupGaps, dupThrough.Format(time.DateOnly), wantLast.Format(time.DateOnly))
		}

		if n >= 2 {
			// Balance break detection: perturbing statement k's opening balance by diff != 0
			// must report a gap with DiffMinor == diff.
			k := rapid.IntRange(1, n-1).Draw(rt, "breakIdx")
			diff := rapid.Int64Range(1, 50_000).Draw(rt, "breakDiff")
			if rapid.Bool().Draw(rt, "negBreak") {
				diff = -diff
			}
			broken := slices.Clone(stmts)
			broken[k].OpeningMinor += diff
			brokenGaps, _ := continuity(sortStatements(broken))
			if len(brokenGaps) != 1 || brokenGaps[0].DiffMinor != diff ||
				!brokenGaps[0].AfterDate.Equal(broken[k-1].LastDate) ||
				!brokenGaps[0].BeforeDate.Equal(broken[k].FirstDate) {
				rt.Fatalf("balance break not detected accurately: got %+v, want diff=%d (%s..%s)",
					brokenGaps, diff, broken[k-1].LastDate.Format(time.DateOnly), broken[k].FirstDate.Format(time.DateOnly))
			}

			// Calendar hole detection with equal balances: exact periods flag DiffMinor == 0,
			// non-exact (row-dated) periods do not.
			holed := slices.Clone(stmts)
			skipDays := rapid.IntRange(1, 15).Draw(rt, "skipDays")
			for i := k; i < n; i++ {
				holed[i].FirstDate = holed[i].FirstDate.AddDate(0, 0, skipDays)
				holed[i].LastDate = holed[i].LastDate.AddDate(0, 0, skipDays)
			}
			holeGaps, _ := continuity(sortStatements(holed))
			if exact {
				if len(holeGaps) != 1 || holeGaps[0].DiffMinor != 0 ||
					!holeGaps[0].AfterDate.Equal(holed[k-1].LastDate) ||
					!holeGaps[0].BeforeDate.Equal(holed[k].FirstDate) {
					rt.Fatalf("exact-period calendar hole not detected: got %+v", holeGaps)
				}
			} else if len(holeGaps) != 0 {
				rt.Fatalf("row-dated statements with joining balances reported unexpected gap: %+v", holeGaps)
			}
		}
	})
}

func TestPropertySubsetSumsAndOrderInvariance(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 10).Draw(rt, "n")
		amounts := make([]int64, n)
		var subsetSum int64
		for i := range n {
			amounts[i] = rapid.Int64Range(-10_000, 10_000).Draw(rt, "amt")
			if rapid.Bool().Draw(rt, "inSubset") {
				subsetSum += amounts[i]
			}
		}
		if !subsetSums(amounts, 0) {
			rt.Fatalf("empty subset must always sum to 0 for %v", amounts)
		}
		if !subsetSums(amounts, subsetSum) {
			rt.Fatalf("subsetSums(%v, %d) = false, want true", amounts, subsetSum)
		}
		perm := rapid.Permutation(slices.Clone(amounts)).Draw(rt, "perm")
		probe := rapid.Int64Range(-20_000, 20_000).Draw(rt, "probe")
		if got, want := subsetSums(perm, probe), subsetSums(amounts, probe); got != want {
			rt.Fatalf("subsetSums not permutation-invariant for target %d: perm=%v vs orig=%v", probe, got, want)
		}

		// Strictly positive amounts can never sum to a negative target or above their total.
		pos := make([]int64, n)
		var posTotal int64
		for i := range n {
			pos[i] = rapid.Int64Range(1, 1000).Draw(rt, "pos")
			posTotal += pos[i]
		}
		if subsetSums(pos, -1) {
			rt.Fatalf("subsetSums(%v, -1) = true, want false", pos)
		}
		if subsetSums(pos, posTotal+1) {
			rt.Fatalf("subsetSums(%v, %d) = true, want false", pos, posTotal+1)
		}
	})
}

// Mandate key numbering is permutation-independent and collision-free even when keys contain
// literal '#' or '\' characters and records have nil or non-nil first amounts.
func TestPropertyMandateNumberKeysOrderIndependentAndCollisionFree(t *testing.T) {
	keyPool := []string{"X", "X#2", `X\Y`, `A\#1`, "RENT"}
	baseDay := time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 10).Draw(rt, "n")
		recs := make([]StandingOrderRec, n)
		for i := range n {
			var firstDate time.Time
			if rapid.Bool().Draw(rt, "hasDate") {
				firstDate = baseDay.AddDate(0, 0, rapid.IntRange(0, 3).Draw(rt, "dayOff"))
			}
			var firstAmt *int64
			if rapid.Bool().Draw(rt, "hasAmt") {
				v := rapid.Int64Range(-500, 500).Draw(rt, "amt")
				firstAmt = &v
			}
			recs[i] = StandingOrderRec{
				BankRef:          rapid.SampledFrom([]string{"112233 00000001", "112233 00000002"}).Draw(rt, "ref"),
				MandateKey:       rapid.SampledFrom(keyPool).Draw(rt, "key"),
				FirstDate:        firstDate,
				FirstAmountMinor: firstAmt,
				HashInput:        []byte(fmt.Sprintf("h-%02d", i)),
			}
		}

		orderFn := func(r *StandingOrderRec) mandateOrder {
			return mandateOrder{r.BankRef, &r.MandateKey, r.FirstDate, r.FirstAmountMinor, r.HashInput}
		}
		numbered := numberKeys(recs, orderFn)
		seen := make(map[[2]string]bool, len(numbered))
		byHash := make(map[string]string, len(numbered))
		for _, r := range numbered {
			k := [2]string{r.BankRef, r.MandateKey}
			if seen[k] {
				rt.Fatalf("duplicate numbered key %v in %+v", k, numbered)
			}
			seen[k] = true
			byHash[string(r.HashInput)] = r.MandateKey
		}

		perm := rapid.Permutation(slices.Clone(recs)).Draw(rt, "perm")
		permNumbered := numberKeys(perm, orderFn)
		for _, r := range permNumbered {
			if got, want := r.MandateKey, byHash[string(r.HashInput)]; got != want {
				rt.Fatalf("key for %s changed under permutation: got %q, want %q", r.HashInput, got, want)
			}
		}
	})
}

func TestPropertySanitiseIdempotentAndSafe(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.StringOf(rapid.OneOf(
			rapid.RuneFrom([]rune{'a', 'b', '0', '9', ' ', '-', '\x00', '£'}),
			rapid.Rune(),
		)).Draw(rt, "raw")
		if rapid.Bool().Draw(rt, "injectInvalidUTF8") {
			raw += "\xff\xfe"
		}

		cleaned := cleanText(raw)
		if !utf8.ValidString(cleaned) {
			rt.Fatalf("cleanText(%q) produced invalid UTF-8: %q", raw, cleaned)
		}
		if strings.ContainsRune(cleaned, '\x00') {
			rt.Fatalf("cleanText(%q) retained NUL: %q", raw, cleaned)
		}
		if again := cleanText(cleaned); again != cleaned {
			rt.Fatalf("cleanText not idempotent: %q -> %q", cleaned, again)
		}

		// cleanJSON idempotency and safety for NUL escapes and lone surrogates.
		cleanedJSON, err := json.Marshal(cleaned)
		if err != nil {
			rt.Fatalf("json.Marshal(%q): %v", cleaned, err)
		}
		payload := json.RawMessage(fmt.Sprintf(`{"k%s":"v%s","arr":[%s]}`,
			rapid.SampledFrom([]string{"", `\u0000`, `\ud800`}).Draw(rt, "kEsc"),
			rapid.SampledFrom([]string{"", `\u0000`, `\ud800`, `\udc00`, `\ud83d\ude00`, `\\u0000`}).Draw(rt, "vEsc"),
			cleanedJSON,
		))
		j1 := cleanJSON(payload)
		if !utf8.Valid(j1) || !json.Valid(j1) {
			rt.Fatalf("cleanJSON(%s) produced invalid JSON/UTF-8: %s", payload, j1)
		}
		if j2 := cleanJSON(j1); string(j2) != string(j1) {
			rt.Fatalf("cleanJSON not idempotent: %s -> %s", j1, j2)
		}

		// BankRef digits-only invariant.
		sc := rapid.StringMatching(`[0-9A-Za-z -]{0,12}`).Draw(rt, "sc")
		an := rapid.StringMatching(`[0-9A-Za-z -]{0,12}`).Draw(rt, "an")
		ref := BankRef(sc, an)
		for _, r := range ref {
			if (r < '0' || r > '9') && r != ' ' {
				rt.Fatalf("BankRef(%q, %q) = %q contains non-digit non-space %q", sc, an, ref, r)
			}
		}
		if ref != "" && strings.Count(ref, " ") != 1 {
			rt.Fatalf("non-empty BankRef(%q, %q) = %q must have exactly one space", sc, an, ref)
		}

		// NormaliseFundName idempotency.
		fund := rapid.StringMatching(`[A-Za-z0-9 \t\n]{0,24}`).Draw(rt, "fund")
		nf := NormaliseFundName(fund)
		if NormaliseFundName(nf) != nf {
			rt.Fatalf("NormaliseFundName not idempotent: %q -> %q", nf, NormaliseFundName(nf))
		}

		// Freetrade productKeys validation: AccountKey must equal Product.
		key := rapid.SampledFrom([]string{ProductSIPP, "other-key", "ACC00001234"}).Draw(rt, "ftKey")
		_, ok := sanitiseInvestmentResult(ProviderFreetrade, InvestmentResult{
			Kind:     InvestmentKindLedger,
			Accounts: []InvestmentAccountRec{{AccountKey: key, Product: ProductSIPP}},
		})
		if want := (key == ProductSIPP); ok != want {
			rt.Fatalf("sanitiseInvestmentResult(freetrade, key=%q) = %v, want %v", key, ok, want)
		}
	})
}

func TestPropertyQuietOnBoundaryInvariant(t *testing.T) {
	baseDay := time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 8).Draw(rt, "nEvents")
		events := make([]store.InvestmentEvent, n)
		for i := range n {
			orderOff := rapid.IntRange(0, 20).Draw(rt, "orderOff")
			orderDay := baseDay.AddDate(0, 0, orderOff)
			var settle *time.Time
			if rapid.Bool().Draw(rt, "hasSettle") {
				s := orderDay.AddDate(0, 0, rapid.IntRange(0, 5).Draw(rt, "settleLag"))
				settle = &s
			}
			events[i] = store.InvestmentEvent{OrderDate: orderDay, SettleDate: settle}
		}
		queryDay := baseDay.AddDate(0, 0, rapid.IntRange(0, 25).Draw(rt, "queryOff"))

		wantQuiet := true
		for _, e := range events {
			eff := e.OrderDate
			if e.SettleDate != nil {
				eff = *e.SettleDate
			}
			if e.OrderDate.Equal(queryDay) || eff.Equal(queryDay) ||
				(e.SettleDate != nil && e.OrderDate.Before(queryDay) && queryDay.Before(*e.SettleDate)) {
				wantQuiet = false
				break
			}
		}
		if got := quietOn(events, queryDay); got != wantQuiet {
			rt.Fatalf("quietOn(..., %s) = %v, want %v", queryDay.Format(time.DateOnly), got, wantQuiet)
		}
	})
}
