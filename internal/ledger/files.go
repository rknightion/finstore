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
// Statements are walked in deterministic order (first date ascending, last date descending,
// exact period before row-dated, opening and closing balances ascending, then raw seq), keeping
// reach: the last date covered so far, the balance on it, and whether a statement ending there
// has an exact (printed) period. A statement starting after reach does not overlap what came
// before; a gap is recorded between the two when its opening balance differs from reach's
// balance, or when both it and reach have exact periods and its first date is later than the
// day after reach's date, so that a skipped month whose money in equals its money out is still
// found, with a difference of 0 (after_date reach's date, before_date its first date, diff
// opening minus reach's balance, raw_seq its own). Statements split by a gap form separate
// contiguous chains.
//
// Each contiguous chain is then checked against the account's live transactions (up to ended_on
// when set): every day's rows must form a connected balance path from the previous balance to
// their closing balance, no single day may combine rows from different import formats, and every
// statement's opening and closing balances must agree with the chain's balances. Overlapping
// statements that duplicate entries (for example two formats covering the same days, or a
// hand-corrected CSV whose edited row changed its key) or contradict each other therefore fail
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
// is after it: the account that continues it holds those days. An account with no statement left
// has no gap and no check.
func (a *applier) recomputeContinuity(ctx context.Context, acc store.Account, at time.Time) error {
	stmts, err := a.core.ListStatements(ctx, acc.ID)
	if err != nil {
		return err
	}
	if acc.EndedOn != nil {
		stmts = slices.DeleteFunc(stmts, func(s store.Statement) bool { return s.FirstDate.After(*acc.EndedOn) })
	}
	stmts = orderStatements(stmts)
	var gaps []store.FileGap
	var through time.Time
	var chains []stmtChain
	if len(stmts) > 0 {
		gaps, through, chains = statementChains(stmts)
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
		return a.core.PutReconciliation(ctx, rec)
	}
	rows, err := a.core.LiveTransactionRows(ctx, acc.ID)
	if err != nil {
		return err
	}
	if acc.EndedOn != nil {
		rows = slices.DeleteFunc(rows, func(r store.DayRow) bool { return r.TxnDate.After(*acc.EndedOn) })
	}
	txBreaks := checkFileChains(chains, rows, acc.EndedOn)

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
	stmts     []store.Statement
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
	gaps, through, _ := statementChains(orderStatements(stmts))
	return gaps, through
}

// statementChains walks ordered non-empty statements and returns the gaps in walk order, the
// last date reached, and the contiguous chains split at each gap.
func statementChains(stmts []store.Statement) ([]store.FileGap, time.Time, []stmtChain) {
	var gaps []store.FileGap
	var chains []stmtChain
	var reachDate time.Time
	var reachBalance int64
	var reachExact bool
	for i, s := range stmts {
		switch {
		case i == 0:
			reachDate, reachBalance, reachExact = s.LastDate, s.ClosingMinor, s.ExactPeriod
			chains = append(chains, stmtChain{firstDate: s.FirstDate, lastDate: s.LastDate, stmts: []store.Statement{s}})
		case s.FirstDate.After(reachDate):
			apart := s.ExactPeriod && reachExact && s.FirstDate.After(reachDate.AddDate(0, 0, 1))
			if s.OpeningMinor != reachBalance || apart {
				gaps = append(gaps, store.FileGap{AccountID: s.AccountID, AfterDate: reachDate, BeforeDate: s.FirstDate,
					DiffMinor: s.OpeningMinor - reachBalance, RawSeq: s.RawSeq})
				chains = append(chains, stmtChain{firstDate: s.FirstDate, lastDate: s.LastDate, stmts: []store.Statement{s}})
			} else {
				cur := &chains[len(chains)-1]
				cur.stmts = append(cur.stmts, s)
				cur.lastDate = s.LastDate
			}
			reachDate, reachBalance, reachExact = s.LastDate, s.ClosingMinor, s.ExactPeriod
		default:
			cur := &chains[len(chains)-1]
			cur.stmts = append(cur.stmts, s)
			switch {
			case s.LastDate.After(reachDate):
				reachDate, reachBalance, reachExact = s.LastDate, s.ClosingMinor, s.ExactPeriod
				cur.lastDate = s.LastDate
			case s.LastDate.Equal(reachDate):
				if s.FirstDate.Equal(reachDate) && s.OpeningMinor == reachBalance && s.ClosingMinor != reachBalance {
					reachBalance = s.ClosingMinor
				}
				reachExact = reachExact || s.ExactPeriod
			}
		}
	}
	return gaps, reachDate, chains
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
// filtered to <= endedOn when endedOn is set) and returns one fileBreak per failing day in
// ascending date order.
func checkFileChains(chains []stmtChain, rows []store.DayRow, endedOn *time.Time) []fileBreak {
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
		breaks = append(breaks, checkOneChain(ch, chainRows, endedOn)...)
	}
	for i, r := range rows {
		if !used[i] {
			breaks = append(breaks, fileBreak{date: r.TxnDate, diff: -r.AmountMinor})
		}
	}
	return dedupeBreaks(breaks)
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

func checkOneChain(ch stmtChain, rows []store.DayRow, endedOn *time.Time) []fileBreak {
	days := groupFileDays(rows)
	if len(days) == 0 {
		return checkEmptyChain(ch, endedOn)
	}
	initialCandidates := chainOpeningCandidates(ch)
	dayClose := make([]int64, len(days))
	var chainOpen *int64
	var prev *int64
	var breaks []fileBreak

	for i, d := range days {
		var openings []int64
		switch {
		case i == 0:
			openings = initialCandidates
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
				if i == 0 {
					oCopy := o
					chainOpen = &oCopy
				}
				break
			}
		}
		prev = matched
		if matched == nil {
			breaks = append(breaks, fileBreak{date: d.date, diff: dayBreakDiff(d, openings)})
		} else if dayHasMultipleSources(d) {
			breaks = append(breaks, fileBreak{date: d.date, diff: 0})
		}
	}
	if len(breaks) > 0 || chainOpen == nil {
		return breaks
	}
	return checkStatementBounds(ch, days, *chainOpen, dayClose, endedOn)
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
	var out []int64
	for _, s := range ch.stmts {
		if s.FirstDate.Equal(ch.firstDate) {
			out = append(out, s.OpeningMinor)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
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
				if d == nil || !slices.ContainsFunc(d.edges, func(e fileEdge) bool { return e.after == s.ClosingMinor }) {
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
