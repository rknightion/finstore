package ledger

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/rknightion/finstore/internal/store"
)

// importFile applies one imported statement to its file-fed account.
//
// An investment format goes to importInvestment, and a bank format on an investment account is
// rejected as account_mismatch.
//
// The file is rejected, with nothing written, when its account is unknown or fed by an API, its
// format has no normaliser, the normaliser refuses it (the statement fails its own checks), or
// it names a bank account (AccountRef) other than the one the account's earlier imports set (its
// bank_ref).
//
// Otherwise its transactions are applied with source "import:<format>" (a row already stored from
// an overlapping statement has the same key, so the same id and hash, and is not stored again),
// one balance snapshot is stored per BalanceRec, one more for the closing balance on the
// statement's last date, and the statement itself as a core.statement row. The account's file
// gaps and reconciliation are then recomputed from all of its statements (see continuity), so the
// result depends on the set of statements held and not on the order they were imported in.
func (a *applier) importFile(ctx context.Context, f *store.ImportFile) error {
	acc, err := a.core.GetAccountBySlug(ctx, f.AccountSlug)
	if errors.Is(err, store.ErrNotFound) {
		return rejected("unknown_account")
	}
	if err != nil {
		return err
	}
	if acc.Feed != feedFile {
		return rejected("api_account")
	}
	investment := strings.HasPrefix(acc.Source, investmentSourcePrefix)
	if _, bank := a.l.files[f.Format]; bank && investment {
		return rejected("account_mismatch")
	}
	if in, ok := a.l.investments[f.Format]; ok {
		return a.importInvestment(ctx, acc, in, f)
	}
	n, ok := a.l.files[f.Format]
	if !ok {
		return rejected("unknown_format")
	}
	fr, err := n.NormaliseFile(File{Seq: f.Seq, AccountSlug: f.AccountSlug, Format: f.Format, Body: f.Body})
	if err != nil {
		return rejectedErr("check_failed", err)
	}
	fr = sanitiseFileResult(fr)
	if fr.FirstDate.IsZero() || fr.LastDate.IsZero() || fr.LastDate.Before(fr.FirstDate) {
		return rejected("bad_result")
	}
	refSet := false
	if fr.AccountRef != "" {
		switch {
		case acc.BankRef == nil:
			refSet = true
			ref := fr.AccountRef
			acc.BankRef = &ref
			if err := a.core.UpsertAccount(ctx, acc); err != nil {
				return err
			}
		case *acc.BankRef != fr.AccountRef:
			return rejected("account_mismatch")
		}
	}
	source := importSourcePrefix + f.Format

	if err := a.core.EnsureReconciliation(ctx, acc.ID, methodFileContinuity); err != nil {
		return err
	}
	for _, t := range fr.Txns {
		if err := a.applyTxn(ctx, acc, source, t, f.ImportedAt); err != nil {
			return err
		}
	}
	for i, b := range fr.Balances {
		if err := a.insertBalance(ctx, acc, i, b); err != nil {
			return err
		}
	}
	closing := BalanceRec{OnDate: fr.LastDate, BalanceMinor: fr.ClosingMinor}
	if err := a.insertBalance(ctx, acc, len(fr.Balances), closing); err != nil {
		return err
	}
	if err := a.core.InsertStatement(ctx, store.Statement{AccountID: acc.ID, RawSeq: a.row.Seq, FirstDate: fr.FirstDate,
		LastDate: fr.LastDate, OpeningMinor: fr.OpeningMinor, ClosingMinor: fr.ClosingMinor, ExactPeriod: fr.PeriodExact}); err != nil {
		return err
	}
	if err := a.recomputeContinuity(ctx, acc, f.ImportedAt); err != nil {
		return err
	}
	if refSet {
		// The account now has a bank reference another source's account may hold.
		return a.checkSharedBankRefs(ctx)
	}
	return nil
}

// recomputeContinuity rebuilds the account's file gaps and file reconciliation state from all of
// its statements and live transactions.
//
// Statements are ordered deterministically (first date ascending, last date descending, exact
// period before row-dated, opening and closing balances ascending, then raw seq) and grouped into
// date-overlapping clusters whose opening and closing balances are resolved from the complete
// balance path across any same-day fragments. A cluster starting after reach does not overlap
// what came before; a gap is recorded between the two when its opening balance differs from
// reach's balance, or when both it and reach have exact periods and its first date is later than
// the day after reach's date, so that a skipped month whose money in equals its money out is still
// found, with a difference of 0 (after_date reach's date, before_date its first date, diff
// opening minus reach's balance, raw_seq its own). Statements split by a gap form separate
// contiguous chains.
//
// Each contiguous chain is then checked against the account's live transactions and per-statement
// balance snapshots (up to ended_on when set): every day's rows must form a connected balance
// path from the previous balance to their closing balance, no single day may combine rows from
// different import formats or duplicate a balanced cycle across overlapping statements, and every
// statement's opening and closing balances must agree with the chain's balances. Overlapping
// statements that duplicate entries (for example two formats covering the same days, or a
// hand-corrected CSV whose edited rows changed their keys) or contradict each other therefore fail
// reconciliation visibly with failed_on naming the earliest failing day, regardless of import
// order.
//
// A gap with a difference of 0 that an accept_gap operator entry names is recorded with that
// entry's reason and is not open (see acceptGaps). break_count is the number of open gaps plus
// failing days. reconciled_through is the last date reached when there is no break, else the
// earlier of the earliest open gap's after_date and the day before failed_on. last_check_at is
// the time of the row being applied, last_check_ok whether there is no break (and no shared bank
// reference), last_diff_minor the earliest break's difference (0 with none), and last_pass_at
// moves to last_check_at on a pass.
//
// For an account with an end (ended_on), statements whose first date is after it and
// transactions dated after it are left out of the check, and no gap is recorded whose later side
// is after it: the account that continues it holds those days. reconciled_through is capped at
// ended_on. An account with no statement left has no gap and no check.
func (a *applier) recomputeContinuity(ctx context.Context, acc store.Account, at time.Time) error {
	stmts, err := a.core.ListStatements(ctx, acc.ID)
	if err != nil {
		return err
	}
	if acc.EndedOn != nil {
		stmts = slices.DeleteFunc(stmts, func(s store.Statement) bool { return s.FirstDate.After(*acc.EndedOn) })
	}
	stmts = orderStatements(stmts)
	var rows []store.DayRow
	var stmtBals map[int64][]store.StatementBalance
	var gaps []store.FileGap
	var through time.Time
	var chains []stmtChain
	if len(stmts) > 0 {
		rows, err = a.core.LiveTransactionRows(ctx, acc.ID)
		if err != nil {
			return err
		}
		if acc.EndedOn != nil {
			rows = slices.DeleteFunc(rows, func(r store.DayRow) bool { return r.TxnDate.After(*acc.EndedOn) })
		}
		bals, err := a.core.StatementBalances(ctx, acc.ID)
		if err != nil {
			return err
		}
		stmtBals = indexStatementBalances(bals)
		gaps, through, chains = statementChains(stmts, rows, stmtBals)
	}
	if acc.EndedOn != nil {
		gaps = slices.DeleteFunc(gaps, func(g store.FileGap) bool { return g.BeforeDate.After(*acc.EndedOn) })
	}
	if err := a.acceptGaps(ctx, acc, gaps); err != nil {
		return err
	}
	if err := a.core.ReplaceFileGaps(ctx, acc.ID, gaps); err != nil {
		return err
	}
	rec, err := a.core.GetReconciliation(ctx, acc.ID)
	if err != nil {
		return err
	}
	if len(stmts) == 0 {
		rec.BreakCount, rec.ReconciledThrough, rec.LastCheckOK, rec.LastDiffMinor, rec.LastCheckAt, rec.FailedOn = 0, nil, nil, nil, nil, nil
		// With no check left, coverage must not fall back to a pass on the excluded statements.
		rec.LastPassAt = nil
		return a.core.PutReconciliation(ctx, rec)
	}
	txBreaks := checkFileChains(chains, rows, acc.EndedOn, stmtBals)

	open := slices.DeleteFunc(slices.Clone(gaps), func(g store.FileGap) bool { return g.AcceptedReason != nil })
	var diff int64
	var failedOn *time.Time
	switch {
	case len(open) > 0 && len(txBreaks) > 0:
		first := txBreaks[0].date
		before := first.AddDate(0, 0, -1)
		failedOn = &first
		if !before.After(open[0].AfterDate) {
			through, diff = before, txBreaks[0].diff
		} else {
			through, diff = open[0].AfterDate, open[0].DiffMinor
		}
	case len(open) > 0:
		through, diff = open[0].AfterDate, open[0].DiffMinor
	case len(txBreaks) > 0:
		first := txBreaks[0].date
		before := first.AddDate(0, 0, -1)
		failedOn = &first
		through, diff = before, txBreaks[0].diff
	}
	if acc.EndedOn != nil && through.After(*acc.EndedOn) {
		through = *acc.EndedOn
	}
	breaks := len(open) + len(txBreaks)
	ok := breaks == 0 && !sharedFlag(rec)
	rec.BreakCount = breaks
	rec.FailedOn = failedOn
	rec.ReconciledThrough = &through
	rec.LastCheckAt = &at
	rec.LastCheckOK = &ok
	rec.LastDiffMinor = &diff
	if ok {
		rec.LastPassAt = &at
	}
	return a.core.PutReconciliation(ctx, rec)
}

// acceptGaps sets AcceptedReason on each gap with a difference of 0 that an accept_gap entry for
// the account, up to and including the row being applied, names by its dates: the newest such
// entry's reason. A gap with a difference is never accepted.
func (a *applier) acceptGaps(ctx context.Context, acc store.Account, gaps []store.FileGap) error {
	if !slices.ContainsFunc(gaps, func(g store.FileGap) bool { return g.DiffMinor == 0 }) {
		return nil
	}
	entries, err := store.OperatorEntriesBefore(ctx, a.q, EntryAcceptGap, acc.Slug, a.row.Seq+1)
	if err != nil {
		return err
	}
	for i := range gaps {
		g := &gaps[i]
		if g.DiffMinor != 0 {
			continue
		}
		for _, e := range entries {
			p, ok := parseAcceptGap(e.Payload)
			if ok && p.AfterDate == g.AfterDate.Format(time.DateOnly) && p.BeforeDate == g.BeforeDate.Format(time.DateOnly) {
				g.AcceptedReason = &p.Reason
				break
			}
		}
	}
	return nil
}

// stmtChain is a maximal run of contiguous or overlapping statements not separated by a gap.
type stmtChain struct {
	firstDate time.Time
	lastDate  time.Time
	openMinor int64
	stmts     []store.Statement
}

type dateCluster struct {
	firstDate       time.Time
	lastDate        time.Time
	stmts           []store.Statement
	openMinor       int64
	closeMinor      int64
	openExact       bool
	closeExact      bool
	isCircuit       bool
	circuitVertices map[int64]bool
}

type stmtTrail struct {
	open      int64
	close     int64
	isCircuit bool
	vertices  map[int64]bool
}

// orderStatements returns a copy of stmts sorted deterministically without relying on RawSeq to
// break ties between statements that differ in period exactness or balances.
func orderStatements(stmts []store.Statement) []store.Statement {
	out := slices.Clone(stmts)
	slices.SortFunc(out, func(a, b store.Statement) int {
		if c := a.FirstDate.Compare(b.FirstDate); c != 0 {
			return c
		}
		if c := b.LastDate.Compare(a.LastDate); c != 0 {
			return c
		}
		if c := cmp.Compare(boolInt(b.ExactPeriod), boolInt(a.ExactPeriod)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.OpeningMinor, b.OpeningMinor); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ClosingMinor, b.ClosingMinor); c != 0 {
			return c
		}
		return cmp.Compare(a.RawSeq, b.RawSeq)
	})
	return out
}

// continuity walks statements and returns the gaps in walk order and the last date reached.
func continuity(stmts []store.Statement) ([]store.FileGap, time.Time) {
	gaps, through, _ := statementChains(orderStatements(stmts), nil, nil)
	return gaps, through
}

// statementChains partitions ordered non-empty statements into date-overlapping clusters, resolves
// each cluster's opening and closing balance (preferring the deduplicated live row trail on
// boundary days so overlapping partial/full same-day statements resolve cleanly, falling back to
// statement-level trails when row data is absent or conflicted), and returns the gaps in walk
// order, the last date reached, and the contiguous chains split at each gap.
func statementChains(stmts []store.Statement, rows []store.DayRow, stmtBals map[int64][]store.StatementBalance) ([]store.FileGap, time.Time, []stmtChain) {
	var clusters []dateCluster
	for _, s := range stmts {
		if len(clusters) == 0 || s.FirstDate.After(clusters[len(clusters)-1].lastDate) {
			clusters = append(clusters, dateCluster{
				firstDate: s.FirstDate,
				lastDate:  s.LastDate,
				stmts:     []store.Statement{s},
			})
			continue
		}
		c := &clusters[len(clusters)-1]
		c.stmts = append(c.stmts, s)
		if s.LastDate.After(c.lastDate) {
			c.lastDate = s.LastDate
		}
	}
	dayRows := indexFileDays(rows)
	for i := range clusters {
		resolveCluster(&clusters[i], dayRows, stmtBals)
	}
	// If a single-day cluster forms an Eulerian circuit (any vertex is a valid start=end), hint
	// its balance from the next cluster when present; the forward walk still prefers the preceding
	// cluster's closing balance if it is in the circuit.
	for i := len(clusters) - 2; i >= 0; i-- {
		c := &clusters[i]
		if c.isCircuit && c.circuitVertices[clusters[i+1].openMinor] {
			c.openMinor = clusters[i+1].openMinor
			c.closeMinor = clusters[i+1].openMinor
		}
	}

	var gaps []store.FileGap
	var chains []stmtChain
	var reachDate time.Time
	var reachBalance int64
	var reachExact bool
	for i := range clusters {
		c := &clusters[i]
		if i == 0 {
			reachDate, reachBalance, reachExact = c.lastDate, c.closeMinor, c.closeExact
			chains = append(chains, stmtChain{
				firstDate: c.firstDate,
				lastDate:  c.lastDate,
				openMinor: c.openMinor,
				stmts:     slices.Clone(c.stmts),
			})
			continue
		}
		if c.isCircuit && c.circuitVertices[reachBalance] {
			c.openMinor = reachBalance
			c.closeMinor = reachBalance
		}
		apart := c.openExact && reachExact && c.firstDate.After(reachDate.AddDate(0, 0, 1))
		if c.openMinor != reachBalance || apart {
			gaps = append(gaps, store.FileGap{
				AccountID:  c.stmts[0].AccountID,
				AfterDate:  reachDate,
				BeforeDate: c.firstDate,
				DiffMinor:  c.openMinor - reachBalance,
				RawSeq:     c.stmts[0].RawSeq,
			})
			chains = append(chains, stmtChain{
				firstDate: c.firstDate,
				lastDate:  c.lastDate,
				openMinor: c.openMinor,
				stmts:     slices.Clone(c.stmts),
			})
		} else {
			cur := &chains[len(chains)-1]
			cur.stmts = append(cur.stmts, c.stmts...)
			cur.lastDate = c.lastDate
		}
		reachDate, reachBalance, reachExact = c.lastDate, c.closeMinor, c.closeExact
	}
	return gaps, reachDate, chains
}

func indexFileDays(rows []store.DayRow) map[string]fileDay {
	if len(rows) == 0 {
		return nil
	}
	days := groupFileDays(rows)
	out := make(map[string]fileDay, len(days))
	for _, d := range days {
		out[dateKey(d.date)] = d
	}
	return out
}

func dayRowEdges(d fileDay) ([][2]int64, bool) {
	if d.badRow || len(d.edges) == 0 {
		return nil, false
	}
	edges := make([][2]int64, len(d.edges))
	for i, e := range d.edges {
		edges[i] = [2]int64{e.before, e.after}
	}
	return edges, true
}

func stmtDayEdges(s store.Statement, day time.Time, stmtBals map[int64][]store.StatementBalance) ([][2]int64, bool) {
	snaps := stmtBals[s.RawSeq]
	if len(snaps) == 0 {
		return nil, false
	}
	rowSnaps := snaps[:len(snaps)-1]
	var edges [][2]int64
	prevBal := s.OpeningMinor
	for _, snap := range rowSnaps {
		if snap.OnDate.Equal(day) {
			edges = append(edges, [2]int64{prevBal, snap.BalanceMinor})
		}
		prevBal = snap.BalanceMinor
	}
	return edges, true
}

func subtractEdges(all, sub [][2]int64) ([][2]int64, bool) {
	need := make(map[[2]int64]int, len(sub))
	for _, e := range sub {
		need[e]++
	}
	rem := make([][2]int64, 0, max(0, len(all)-len(sub)))
	for _, e := range all {
		if need[e] > 0 {
			need[e]--
			continue
		}
		rem = append(rem, e)
	}
	for _, n := range need {
		if n > 0 {
			return nil, false
		}
	}
	return rem, true
}

func pickRichestBoundaryStmt(stmts []store.Statement, day time.Time, stmtBals map[int64][]store.StatementBalance) store.Statement {
	best := stmts[0]
	if len(stmts) == 1 || len(stmtBals) == 0 {
		return best
	}
	bestEdges, _ := stmtDayEdges(best, day, stmtBals)
	bestCount := len(bestEdges)
	for _, s := range stmts[1:] {
		edges, _ := stmtDayEdges(s, day, stmtBals)
		if len(edges) > bestCount {
			best, bestCount = s, len(edges)
		}
	}
	return best
}

func resolveCluster(c *dateCluster, dayRows map[string]fileDay, stmtBals map[int64][]store.StatementBalance) {
	for _, s := range c.stmts {
		if s.FirstDate.Equal(c.firstDate) && s.ExactPeriod {
			c.openExact = true
		}
		if s.LastDate.Equal(c.lastDate) && s.ExactPeriod {
			c.closeExact = true
		}
	}
	if c.firstDate.Equal(c.lastDate) {
		if d, ok := dayRows[dateKey(c.firstDate)]; ok {
			if edges, ok := dayRowEdges(d); ok {
				if tr, ok := evalStmtTrail(edges); ok {
					stmtOpens := make(map[int64]bool, len(c.stmts))
					stmtCloses := make(map[int64]bool, len(c.stmts))
					for _, s := range c.stmts {
						stmtOpens[s.OpeningMinor] = true
						stmtCloses[s.ClosingMinor] = true
					}
					if !tr.isCircuit {
						if stmtOpens[tr.open] && stmtCloses[tr.close] {
							c.openMinor = tr.open
							c.closeMinor = tr.close
							return
						}
					} else {
						valid := make(map[int64]bool)
						for v := range tr.vertices {
							if stmtOpens[v] && stmtCloses[v] {
								valid[v] = true
							}
						}
						if len(valid) == 1 {
							for v := range valid {
								c.openMinor = v
								c.closeMinor = v
							}
							return
						}
						if len(valid) > 1 {
							c.isCircuit = true
							c.circuitVertices = valid
							for _, s := range c.stmts {
								if valid[s.OpeningMinor] {
									c.openMinor = s.OpeningMinor
									c.closeMinor = s.OpeningMinor
									return
								}
							}
						}
					}
				}
			}
		}
		if tr, ok := resolveStmtTrail(c.stmts); ok {
			if tr.isCircuit {
				c.isCircuit = true
				c.circuitVertices = tr.vertices
				c.openMinor = c.stmts[0].OpeningMinor
				c.closeMinor = c.stmts[0].OpeningMinor
				return
			}
			c.openMinor = tr.open
			c.closeMinor = tr.close
			return
		}
		c.openMinor = c.stmts[0].OpeningMinor
		c.closeMinor = c.stmts[0].ClosingMinor
		return
	}

	var multiStarts, dayStarts []store.Statement
	var multiEnds, dayEnds []store.Statement
	for _, s := range c.stmts {
		if s.FirstDate.Equal(c.firstDate) {
			if s.LastDate.Equal(c.firstDate) {
				dayStarts = append(dayStarts, s)
			} else {
				multiStarts = append(multiStarts, s)
			}
		}
		if s.LastDate.Equal(c.lastDate) {
			if s.FirstDate.Equal(c.lastDate) {
				dayEnds = append(dayEnds, s)
			} else {
				multiEnds = append(multiEnds, s)
			}
		}
	}

	openStmt := pickRichestBoundaryStmt(multiStarts, c.firstDate, stmtBals)
	c.openMinor = openStmt.OpeningMinor
	resolvedOpen := false
	firstEdges, hasFirstEdges := dayRowEdges(dayRows[dateKey(c.firstDate)])
	if hasFirstEdges {
		if tr, ok := evalStmtTrail(firstEdges); ok && !tr.isCircuit &&
			(slices.ContainsFunc(multiStarts, func(s store.Statement) bool { return s.OpeningMinor == tr.open }) ||
				slices.ContainsFunc(dayStarts, func(s store.Statement) bool { return s.OpeningMinor == tr.open })) {
			c.openMinor = tr.open
			resolvedOpen = true
		}
	}
	if !resolvedOpen && len(dayStarts) > 0 {
		if hasFirstEdges {
			if sub, ok := stmtDayEdges(openStmt, c.firstDate, stmtBals); ok {
				if rem, ok := subtractEdges(firstEdges, sub); ok {
					if tr, ok := evalStmtTrail(rem); ok && !tr.isCircuit && tr.close == c.openMinor &&
						slices.ContainsFunc(dayStarts, func(s store.Statement) bool { return s.OpeningMinor == tr.open }) {
						c.openMinor = tr.open
					}
				}
			}
		} else if tr, ok := resolveStmtTrail(dayStarts); ok && !tr.isCircuit && tr.close == c.openMinor {
			c.openMinor = tr.open
		}
	}

	closeStmt := pickRichestBoundaryStmt(multiEnds, c.lastDate, stmtBals)
	c.closeMinor = closeStmt.ClosingMinor
	resolvedClose := false
	lastEdges, hasLastEdges := dayRowEdges(dayRows[dateKey(c.lastDate)])
	if hasLastEdges {
		if tr, ok := evalStmtTrail(lastEdges); ok && !tr.isCircuit &&
			(slices.ContainsFunc(multiEnds, func(s store.Statement) bool { return s.ClosingMinor == tr.close }) ||
				slices.ContainsFunc(dayEnds, func(s store.Statement) bool { return s.ClosingMinor == tr.close })) {
			c.closeMinor = tr.close
			resolvedClose = true
		}
	}
	if !resolvedClose && len(dayEnds) > 0 {
		if hasLastEdges {
			if sub, ok := stmtDayEdges(closeStmt, c.lastDate, stmtBals); ok {
				if rem, ok := subtractEdges(lastEdges, sub); ok {
					if tr, ok := evalStmtTrail(rem); ok && !tr.isCircuit && tr.open == c.closeMinor &&
						slices.ContainsFunc(dayEnds, func(s store.Statement) bool { return s.ClosingMinor == tr.close }) {
						c.closeMinor = tr.close
					}
				}
			}
		} else if tr, ok := resolveStmtTrail(dayEnds); ok && !tr.isCircuit && tr.open == c.closeMinor {
			c.closeMinor = tr.close
		}
	}
}

func resolveStmtTrail(stmts []store.Statement) (stmtTrail, bool) {
	edges := make([][2]int64, len(stmts))
	for i, s := range stmts {
		edges[i] = [2]int64{s.OpeningMinor, s.ClosingMinor}
	}
	if tr, ok := evalStmtTrail(edges); ok {
		return tr, true
	}
	seen := make(map[[2]int64]bool, len(edges))
	dedup := make([][2]int64, 0, len(edges))
	for _, e := range edges {
		if !seen[e] {
			seen[e] = true
			dedup = append(dedup, e)
		}
	}
	if len(dedup) < len(edges) {
		return evalStmtTrail(dedup)
	}
	return stmtTrail{}, false
}

func evalStmtTrail(edges [][2]int64) (stmtTrail, bool) {
	if len(edges) == 0 {
		return stmtTrail{}, false
	}
	outDeg := make(map[int64]int, len(edges)+1)
	inDeg := make(map[int64]int, len(edges)+1)
	adj := make(map[int64][]int64, len(edges)+1)
	for _, e := range edges {
		outDeg[e[0]]++
		inDeg[e[1]]++
		adj[e[0]] = append(adj[e[0]], e[1])
		adj[e[1]] = append(adj[e[1]], e[0])
	}
	visited := make(map[int64]bool, len(adj))
	queue := []int64{edges[0][0]}
	visited[edges[0][0]] = true
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		for _, w := range adj[u] {
			if !visited[w] {
				visited[w] = true
				queue = append(queue, w)
			}
		}
	}
	if len(visited) != len(adj) {
		return stmtTrail{}, false
	}
	var starts, ends []int64
	for v := range adj {
		switch outDeg[v] - inDeg[v] {
		case 0:
		case 1:
			starts = append(starts, v)
		case -1:
			ends = append(ends, v)
		default:
			return stmtTrail{}, false
		}
	}
	switch {
	case len(starts) == 1 && len(ends) == 1:
		return stmtTrail{open: starts[0], close: ends[0]}, true
	case len(starts) == 0 && len(ends) == 0:
		return stmtTrail{isCircuit: true, vertices: visited}, true
	default:
		return stmtTrail{}, false
	}
}

// fileBreak is one day where stored transactions or overlapping statements fail balance checks.
type fileBreak struct {
	date time.Time
	diff int64
}

type fileEdge struct {
	before int64
	after  int64
	source string
}

type fileDay struct {
	date   time.Time
	sum    int64
	edges  []fileEdge
	badRow bool
}

// fileRowBalance reads the running balance in minor units from an imported row's JSON content.
func fileRowBalance(content json.RawMessage) (int64, bool) {
	var doc struct {
		Balance *int64 `json:"balance"`
	}
	if err := json.Unmarshal(content, &doc); err != nil || doc.Balance == nil {
		return 0, false
	}
	return *doc.Balance, true
}

// checkFileChains validates each contiguous statement chain against live transactions (already
// filtered to <= endedOn when endedOn is set) and per-statement balance snapshots, returning one
// fileBreak per failing day in ascending date order.
func checkFileChains(chains []stmtChain, rows []store.DayRow, endedOn *time.Time, stmtBals map[int64][]store.StatementBalance) []fileBreak {
	used := make([]bool, len(rows))
	var breaks []fileBreak
	for _, ch := range chains {
		chainEnd := ch.lastDate
		if endedOn != nil && chainEnd.After(*endedOn) {
			chainEnd = *endedOn
		}
		var chainRows []store.DayRow
		for i, r := range rows {
			if !r.TxnDate.Before(ch.firstDate) && !r.TxnDate.After(chainEnd) {
				used[i] = true
				chainRows = append(chainRows, r)
			}
		}
		breaks = append(breaks, checkOneChain(ch, chainRows, endedOn, stmtBals)...)
	}
	for i, r := range rows {
		if !used[i] {
			breaks = append(breaks, fileBreak{date: r.TxnDate, diff: -r.AmountMinor})
		}
	}
	return dedupeBreaks(breaks)
}

func indexStatementBalances(bals []store.StatementBalance) map[int64][]store.StatementBalance {
	if len(bals) == 0 {
		return nil
	}
	out := make(map[int64][]store.StatementBalance)
	for _, b := range bals {
		out[b.RawSeq] = append(out[b.RawSeq], b)
	}
	return out
}

type stmtDaySpan struct {
	rowCount  int
	edges     [][2]int64
	hasBefore bool
	hasAfter  bool
}

type stmtDayIndex struct {
	allHaveSnapshots bool
	byDay            map[string][]stmtDaySpan
}

func dateKey(t time.Time) string { return t.Format(time.DateOnly) }

func buildStmtDayIndex(ch stmtChain, days []fileDay, stmtBals map[int64][]store.StatementBalance) stmtDayIndex {
	if len(stmtBals) == 0 {
		return stmtDayIndex{}
	}
	idx := stmtDayIndex{
		allHaveSnapshots: true,
		byDay:            make(map[string][]stmtDaySpan, len(days)),
	}
	for _, s := range ch.stmts {
		snaps := stmtBals[s.RawSeq]
		if len(snaps) == 0 {
			idx.allHaveSnapshots = false
			continue
		}
		// importFile records one balance snapshot per statement row in chronological order plus
		// one trailing closing snapshot; drop the trailing snapshot to recover exact row edges.
		rowSnaps := snaps[:len(snaps)-1]
		dayEdges := make(map[string][][2]int64)
		prevBal := s.OpeningMinor
		for _, snap := range rowSnaps {
			k := dateKey(snap.OnDate)
			dayEdges[k] = append(dayEdges[k], [2]int64{prevBal, snap.BalanceMinor})
			prevBal = snap.BalanceMinor
		}
		for _, fd := range days {
			if fd.date.Before(s.FirstDate) || fd.date.After(s.LastDate) {
				continue
			}
			k := dateKey(fd.date)
			edges := dayEdges[k]
			span := stmtDaySpan{
				rowCount:  len(edges),
				edges:     edges,
				hasBefore: s.FirstDate.Before(fd.date),
				hasAfter:  s.LastDate.After(fd.date),
			}
			idx.byDay[k] = append(idx.byDay[k], span)
		}
	}
	return idx
}

func groupFileDays(rows []store.DayRow) []fileDay {
	var days []fileDay
	for _, r := range rows {
		if len(days) == 0 || !days[len(days)-1].date.Equal(r.TxnDate) {
			days = append(days, fileDay{date: r.TxnDate})
		}
		d := &days[len(days)-1]
		d.sum += r.AmountMinor
		bal, ok := fileRowBalance(r.Content)
		if !ok {
			d.badRow = true
			continue
		}
		d.edges = append(d.edges, fileEdge{
			before: bal - r.AmountMinor,
			after:  bal,
			source: r.Source,
		})
	}
	return days
}

func checkOneChain(ch stmtChain, rows []store.DayRow, endedOn *time.Time, stmtBals map[int64][]store.StatementBalance) []fileBreak {
	days := groupFileDays(rows)
	if len(days) == 0 {
		return checkEmptyChain(ch, endedOn)
	}
	dayIdx := buildStmtDayIndex(ch, days, stmtBals)
	candidates := chainOpeningCandidates(ch)
	var best []fileBreak
	for i, startOpen := range candidates {
		got := checkOneChainFrom(ch, days, startOpen, endedOn, dayIdx)
		if len(got) == 0 {
			return nil
		}
		if i == 0 || betterBreaks(got, best) {
			best = got
		}
	}
	return best
}

func betterBreaks(a, b []fileBreak) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a[0].date.After(b[0].date)
}

func checkOneChainFrom(ch stmtChain, days []fileDay, startOpen int64, endedOn *time.Time, dayIdx stmtDayIndex) []fileBreak {
	dayClose := make([]int64, len(days))
	var prev *int64
	var breaks []fileBreak

	for i, d := range days {
		var openings []int64
		switch {
		case i == 0:
			openings = []int64{startOpen}
		case prev != nil:
			openings = []int64{*prev}
		default:
			openings = distinctSortedBefores(d)
		}
		var matched *int64
		for _, o := range openings {
			if dayPathOK(d, o) {
				c := o + d.sum
				matched = &c
				dayClose[i] = c
				break
			}
		}
		prev = matched
		if matched == nil {
			breaks = append(breaks, fileBreak{date: d.date, diff: dayBreakDiff(d, openings)})
		} else if dayHasMultipleSources(d) || dayHasStatementOverlapConflict(d, dayIdx.byDay[dateKey(d.date)], dayIdx.allHaveSnapshots) {
			breaks = append(breaks, fileBreak{date: d.date, diff: 0})
		}
	}
	if len(breaks) > 0 {
		return breaks
	}
	return checkStatementBounds(ch, days, startOpen, dayClose, endedOn)
}

// dayHasStatementOverlapConflict reports whether overlapping statements on d have evidence of
// duplicated or conflicting transactions (disagreeing with a strictly spanning statement's row
// count, conflicting day-boundary prefixes/suffixes, incompatible overlapping row sequences, or
// excess live edges forming a directed cycle), while still allowing disjoint same-day fragments
// (including separate round trips revisiting the same balance) and identical deduplicated overlaps.
func dayHasStatementOverlapConflict(d fileDay, spans []stmtDaySpan, allHaveSnapshots bool) bool {
	if len(spans) == 0 {
		return false
	}
	liveCount := len(d.edges)

	maxRows := 0
	for _, sp := range spans {
		if sp.hasBefore && sp.hasAfter && sp.rowCount != liveCount {
			return true
		}
		if sp.rowCount > maxRows {
			maxRows = sp.rowCount
		}
	}
	if maxRows >= liveCount {
		return false
	}

	active := make([]stmtDaySpan, 0, len(spans))
	allPrefix := true
	allSuffix := true
	for _, sp := range spans {
		if sp.rowCount == 0 {
			continue
		}
		active = append(active, sp)
		if !sp.hasBefore {
			allPrefix = false
		}
		if !sp.hasAfter {
			allSuffix = false
		}
	}
	if len(active) < 2 {
		return allHaveSnapshots
	}
	if allPrefix || allSuffix {
		return true
	}

	liveEdge := make(map[[2]int64]int, len(d.edges))
	for _, e := range d.edges {
		liveEdge[[2]int64{e.before, e.after}]++
	}

	maxStmtEdge := make(map[[2]int64]int)
	unique := make([]stmtDaySpan, 0, len(active))
	for _, sp := range active {
		for e, n := range countEdges(sp.edges) {
			if n > maxStmtEdge[e] {
				maxStmtEdge[e] = n
			}
		}
		if !slices.ContainsFunc(unique, func(u stmtDaySpan) bool {
			return u.hasBefore == sp.hasBefore && u.hasAfter == sp.hasAfter && slices.Equal(u.edges, sp.edges)
		}) {
			unique = append(unique, sp)
		}
	}

	for i := range unique {
		for j := i + 1; j < len(unique); j++ {
			if !spansPairCompatible(unique[i], unique[j], liveEdge) {
				return true
			}
		}
	}

	// Excess live edges beyond any single statement's count forming a directed cycle indicate a
	// duplicated zero-sum cycle (for example editing both descriptions of a credit/debit pair).
	var excess [][2]int64
	for e, n := range liveEdge {
		if n > maxStmtEdge[e] {
			excess = append(excess, e)
		}
	}
	return hasDirectedCycle(excess)
}

func countEdges(edges [][2]int64) map[[2]int64]int {
	out := make(map[[2]int64]int, len(edges))
	for _, e := range edges {
		out[e]++
	}
	return out
}

func spansPairCompatible(a, b stmtDaySpan, liveEdge map[[2]int64]int) bool {
	if a.hasBefore && b.hasBefore {
		n := min(len(a.edges), len(b.edges))
		if !slices.Equal(a.edges[:n], b.edges[:n]) {
			return false
		}
	}
	if a.hasAfter && b.hasAfter {
		n := min(len(a.edges), len(b.edges))
		if !slices.Equal(a.edges[len(a.edges)-n:], b.edges[len(b.edges)-n:]) {
			return false
		}
	}

	cntA := countEdges(a.edges)
	cntB := countEdges(b.edges)
	var req map[[2]int64]int
	for e, na := range cntA {
		if nb := cntB[e]; nb > 0 && na+nb > liveEdge[e] {
			if req == nil {
				req = make(map[[2]int64]int)
			}
			req[e] = na + nb - liveEdge[e]
		}
	}
	if len(req) == 0 {
		return true
	}

	coversReq := func(overlap [][2]int64) bool {
		if len(overlap) == 0 {
			return false
		}
		have := countEdges(overlap)
		for e, need := range req {
			if have[e] < need {
				return false
			}
		}
		return true
	}

	if len(a.edges) <= len(b.edges) && coversReq(a.edges) && subsliceFits(a, b) {
		return true
	}
	if len(b.edges) <= len(a.edges) && coversReq(b.edges) && subsliceFits(b, a) {
		return true
	}
	if !a.hasAfter && !b.hasBefore {
		maxK := min(len(a.edges), len(b.edges)) - 1
		for k := 1; k <= maxK; k++ {
			if slices.Equal(a.edges[len(a.edges)-k:], b.edges[:k]) && coversReq(b.edges[:k]) {
				return true
			}
		}
	}
	if !b.hasAfter && !a.hasBefore {
		maxK := min(len(a.edges), len(b.edges)) - 1
		for k := 1; k <= maxK; k++ {
			if slices.Equal(b.edges[len(b.edges)-k:], a.edges[:k]) && coversReq(a.edges[:k]) {
				return true
			}
		}
	}
	return false
}

// subsliceFits reports whether inner.edges appears as a contiguous subslice of outer.edges at a
// position permitted by their hasBefore/hasAfter day-boundary anchors.
func subsliceFits(inner, outer stmtDaySpan) bool {
	n, m := len(inner.edges), len(outer.edges)
	if n > m {
		return false
	}
	startMin, startMax := 0, m-n
	if inner.hasBefore {
		startMax = 0
	}
	if inner.hasAfter {
		startMin = m - n
	}
	if startMin > startMax {
		return false
	}
	for i := startMin; i <= startMax; i++ {
		if slices.Equal(outer.edges[i:i+n], inner.edges) {
			return true
		}
	}
	return false
}

func hasDirectedCycle(edges [][2]int64) bool {
	if len(edges) == 0 {
		return false
	}
	inDeg := make(map[int64]int, len(edges)*2)
	adj := make(map[int64][]int64, len(edges)*2)
	for _, e := range edges {
		if e[0] == e[1] {
			return true
		}
		if _, ok := inDeg[e[0]]; !ok {
			inDeg[e[0]] = 0
		}
		inDeg[e[1]]++
		adj[e[0]] = append(adj[e[0]], e[1])
	}
	queue := make([]int64, 0, len(inDeg))
	for v, deg := range inDeg {
		if deg == 0 {
			queue = append(queue, v)
		}
	}
	visited := 0
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		visited++
		for _, w := range adj[u] {
			inDeg[w]--
			if inDeg[w] == 0 {
				queue = append(queue, w)
			}
		}
	}
	return visited < len(inDeg)
}

func checkEmptyChain(ch stmtChain, endedOn *time.Time) []fileBreak {
	var breaks []fileBreak
	base := ch.stmts[0].OpeningMinor
	for _, s := range ch.stmts {
		if s.OpeningMinor != base {
			breaks = append(breaks, fileBreak{date: s.FirstDate, diff: s.OpeningMinor - base})
			continue
		}
		if (endedOn == nil || !s.LastDate.After(*endedOn)) && s.ClosingMinor != base {
			breaks = append(breaks, fileBreak{date: s.LastDate, diff: s.ClosingMinor - base})
		}
	}
	return breaks
}

func chainOpeningCandidates(ch stmtChain) []int64 {
	out := []int64{ch.openMinor}
	var rest []int64
	for _, s := range ch.stmts {
		if s.FirstDate.Equal(ch.firstDate) && s.OpeningMinor != ch.openMinor {
			rest = append(rest, s.OpeningMinor)
		}
	}
	slices.Sort(rest)
	return append(out, slices.Compact(rest)...)
}

func distinctSortedBefores(d fileDay) []int64 {
	out := make([]int64, 0, len(d.edges))
	for _, e := range d.edges {
		out = append(out, e.before)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// dayPathOK reports whether d's edges form an Eulerian trail from open to open + d.sum using
// every edge once. By Euler's theorem this holds if and only if the degree balance matches and
// all balance nodes with incident edges are weakly connected to open.
func dayPathOK(d fileDay, open int64) bool {
	if d.badRow || len(d.edges) == 0 {
		return false
	}
	closeBal := open + d.sum
	outDeg := make(map[int64]int, len(d.edges)+1)
	inDeg := make(map[int64]int, len(d.edges)+1)
	adj := make(map[int64][]int64, len(d.edges)+1)
	for _, e := range d.edges {
		outDeg[e.before]++
		inDeg[e.after]++
		adj[e.before] = append(adj[e.before], e.after)
		adj[e.after] = append(adj[e.after], e.before)
	}
	if outDeg[open] == 0 {
		return false
	}
	for v := range adj {
		delta := outDeg[v] - inDeg[v]
		switch {
		case open == closeBal:
			if delta != 0 {
				return false
			}
		case v == open:
			if delta != 1 {
				return false
			}
		case v == closeBal:
			if delta != -1 {
				return false
			}
		default:
			if delta != 0 {
				return false
			}
		}
	}
	visited := make(map[int64]bool, len(adj))
	queue := []int64{open}
	visited[open] = true
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		for _, w := range adj[u] {
			if !visited[w] {
				visited[w] = true
				queue = append(queue, w)
			}
		}
	}
	return len(visited) == len(adj)
}

func dayHasMultipleSources(d fileDay) bool {
	if len(d.edges) < 2 {
		return false
	}
	first := d.edges[0].source
	for _, e := range d.edges[1:] {
		if e.source != first {
			return true
		}
	}
	return false
}

func dayBreakDiff(d fileDay, openings []int64) int64 {
	if d.badRow || len(openings) == 0 || len(d.edges) == 0 {
		return 0
	}
	got := openings[0] + d.sum
	gotBig := big.NewInt(got)
	dist := func(x int64) *big.Int {
		v := big.NewInt(x)
		return v.Abs(v.Sub(v, gotBig))
	}
	best := d.edges[0].after
	bestDist := dist(best)
	for _, e := range d.edges[1:] {
		cur := dist(e.after)
		if c := cur.Cmp(bestDist); c < 0 || (c == 0 && e.after < best) {
			best, bestDist = e.after, cur
		}
	}
	return best - got
}

func checkStatementBounds(ch stmtChain, days []fileDay, chainOpen int64, dayClose []int64, endedOn *time.Time) []fileBreak {
	balBefore := func(on time.Time) int64 {
		bal := chainOpen
		for i, d := range days {
			if d.date.Before(on) {
				bal = dayClose[i]
			} else {
				break
			}
		}
		return bal
	}
	balAfter := func(on time.Time) int64 {
		bal := chainOpen
		for i, d := range days {
			if !d.date.After(on) {
				bal = dayClose[i]
			} else {
				break
			}
		}
		return bal
	}
	dayAt := func(on time.Time) *fileDay {
		for i := range days {
			if days[i].date.Equal(on) {
				return &days[i]
			}
		}
		return nil
	}
	var breaks []fileBreak
	for _, s := range ch.stmts {
		wantBefore := balBefore(s.FirstDate)
		if s.OpeningMinor != wantBefore {
			d := dayAt(s.FirstDate)
			if d == nil || !slices.ContainsFunc(d.edges, func(e fileEdge) bool { return e.before == s.OpeningMinor }) {
				breaks = append(breaks, fileBreak{date: s.FirstDate, diff: s.OpeningMinor - wantBefore})
			}
		}
		if endedOn == nil || !s.LastDate.After(*endedOn) {
			wantAfter := balAfter(s.LastDate)
			if s.ClosingMinor != wantAfter {
				d := dayAt(s.LastDate)
				if d == nil || (s.ClosingMinor != balBefore(s.LastDate) &&
					!slices.ContainsFunc(d.edges, func(e fileEdge) bool { return e.after == s.ClosingMinor })) {
					breaks = append(breaks, fileBreak{date: s.LastDate, diff: s.ClosingMinor - wantAfter})
				}
			}
		}
	}
	if endedOn == nil || !ch.lastDate.After(*endedOn) {
		wantAfter := balAfter(ch.lastDate)
		var endClosings []int64
		matchedEnd := false
		for _, s := range ch.stmts {
			if s.LastDate.Equal(ch.lastDate) {
				if s.ClosingMinor == wantAfter {
					matchedEnd = true
					break
				}
				endClosings = append(endClosings, s.ClosingMinor)
			}
		}
		if !matchedEnd && len(endClosings) > 0 {
			slices.Sort(endClosings)
			breaks = append(breaks, fileBreak{date: ch.lastDate, diff: endClosings[0] - wantAfter})
		}
	}
	return breaks
}

func dedupeBreaks(breaks []fileBreak) []fileBreak {
	if len(breaks) <= 1 {
		return breaks
	}
	slices.SortFunc(breaks, func(a, b fileBreak) int {
		if c := a.date.Compare(b.date); c != 0 {
			return c
		}
		if c := cmp.Compare(boolInt(a.diff == 0), boolInt(b.diff == 0)); c != 0 {
			return c
		}
		return cmp.Compare(a.diff, b.diff)
	})
	return slices.CompactFunc(breaks, func(a, b fileBreak) bool { return a.date.Equal(b.date) })
}
