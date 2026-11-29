package app

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rknightion/finstore/internal/semconv"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/telemetry"
	"github.com/rknightion/finstore/internal/truelayer"
	"github.com/rknightion/finstore/internal/workday"
)

// consentStates is every state the consent gauge reports, so a state the consent has left reads 0
// and not "no data".
var consentStates = []string{"awaiting_approval", "active", "lost", "expired", "replaced"}

// dumpStatus is the file deploy/finstore-dump.sh writes after a good dump.
type dumpStatus struct {
	FinishedAt time.Time `json:"finished_at"`
	Bytes      int64     `json:"bytes"`
}

// readDumpStatus returns the finish time of the last good dump, or false when the file is absent
// or unreadable: no dump yet is a state the "dump stale" alert reports, not an error here.
func readDumpStatus(path string) (time.Time, bool) {
	if path == "" {
		return time.Time{}, false
	}
	b, err := os.ReadFile(path) // #nosec G304 -- the operator's configured path
	if err != nil {
		return time.Time{}, false
	}
	var s dumpStatus
	if err := json.Unmarshal(b, &s); err != nil || s.FinishedAt.IsZero() {
		return time.Time{}, false
	}
	return s.FinishedAt, true
}

// statusPublisher turns the database's state into gauges once a minute. Everything it sends is a
// state, a count or a time; the only label taken from data is an account's short name.
type statusPublisher struct {
	st       *store.Store
	m        *telemetry.Metrics
	log      *slog.Logger
	dumpFile string
	now      func() time.Time
	// loc is the operator's time zone, whose calendar days the reconciliation grace counts.
	loc *time.Location
	// sources are the configured sources (Monzo, and each TrueLayer connection when TrueLayer is
	// configured). The run and connect-attempt gauges read only these, so a source retired from the
	// configuration stops alerting on the rows it left behind.
	sources []string
}

// publishRunState sends the gauges the run alerts read, all from the database: each kind of run's
// latest result, when each source was last rate limited, whether each current consent has its
// history, and the connect attempts that expired unused. A source with nothing to say for a gauge
// is skipped, so an alert never sees a series for it (a source never rate limited has no
// last_rate_limited point, and a source without an active current consent has no history_ok
// series: it is dropped when it leaves the query). Run kinds an operator command writes (import, capture) are never read.
func (p *statusPublisher) publishRunState(ctx context.Context) error {
	db := p.st.DB()
	runs, err := store.LatestRuns(ctx, db, p.sources)
	if err != nil {
		return err
	}
	for _, r := range runs {
		p.m.LastRun(ctx, r.Source, r.Kind, r.OK, r.FinishedAt)
	}
	limited, err := store.LastRateLimited(ctx, db)
	if err != nil {
		return err
	}
	for _, r := range limited {
		p.m.LastRateLimited(ctx, r.Source, r.FinishedAt)
	}
	reads, err := store.LastMandateReads(ctx, db, p.sources, truelayer.MandateEndpoints())
	if err != nil {
		return err
	}
	for _, r := range reads {
		p.m.MandatesLastRead(ctx, r.Source, r.FetchedAt)
	}
	history, err := store.ConsentHistory(ctx, db)
	if err != nil {
		return err
	}
	// The whole set at once: a source whose consent is no longer active and current drops out of the
	// query, and its series must go with it (a lost consent is Consent Lost's to report, not History
	// Missing's).
	published := make(map[string]bool, len(history))
	for _, h := range history {
		published[h.Source] = h.OK
	}
	p.m.ReplaceConsentHistory(published)
	unanswered, err := store.UnansweredConnects(ctx, db, p.now(), p.sources)
	if err != nil {
		return err
	}
	for _, u := range unanswered {
		p.m.ConnectsUnanswered(ctx, u.Source, u.Count)
	}
	return nil
}

// mismatchOverdue reports whether an account's mismatch should raise the alert now. A bank that
// reconciles by running balance (Lloyds) adds a payment to the balance as it arrives but lists it
// only on the day it posts it, which for a payment at a weekend or on a bank holiday is the next
// working day. So a running_balance account whose rows all add up, with no gap, and whose only
// fault is a difference from the bank's balance, is given until the end of the first working day
// after its last passing check. Any other mismatch is overdue at once, and so is one on an account
// that has never passed.
func mismatchOverdue(c store.CoverageRow, rec store.Reconciliation, hasRec bool, now time.Time, loc *time.Location) bool {
	if c.ReconciliationState != store.StateMismatch {
		return false
	}
	if !hasRec || rec.Method != store.MethodRunningBalance || c.FailedOn != nil || len(c.Gaps) > 0 || rec.LastPassAt == nil {
		return true
	}
	return !now.Before(workday.EndOfNextWorkingDay(*rec.LastPassAt, loc))
}

func (p *statusPublisher) run(ctx context.Context) error {
	p.m.Up(ctx)
	if at, ok := readDumpStatus(p.dumpFile); ok {
		p.m.DumpSucceeded(ctx, at)
	} else if p.dumpFile != "" {
		if _, err := os.Stat(p.dumpFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			p.log.WarnContext(ctx, "dump status file not readable", semconv.LogOutcome, "error")
		}
	}
	db := p.st.DB()
	if _, err := store.ExpireConnectAttempts(ctx, db, p.now()); err != nil {
		return err
	}
	sources, err := store.SyncStatus(ctx, db)
	if err != nil {
		return err
	}
	for _, s := range sources {
		if s.ConsentState == nil {
			continue
		}
		p.m.ConsentState(ctx, s.Source, *s.ConsentState, consentStates)
		if s.ExpectedExpiryAt != nil {
			p.m.ConsentExpiry(ctx, s.Source, *s.ExpectedExpiryAt)
		}
		if s.LastSyncOKAt != nil {
			p.m.SyncSucceeded(ctx, s.Source, *s.LastSyncOKAt)
		}
	}
	if err := p.publishRunState(ctx); err != nil {
		return err
	}
	coverage, err := store.Coverage(ctx, db)
	if err != nil {
		return err
	}
	core, err := store.NewCore(db, store.SchemaCore)
	if err != nil {
		return err
	}
	unresolved, err := core.UnresolvedMandates(ctx)
	if err != nil {
		return err
	}
	for source, n := range unresolved {
		p.m.MandatesUnresolved(ctx, source, n)
	}
	accounts, err := core.ListAccounts(ctx)
	if err != nil {
		return err
	}
	recs, err := core.ListReconciliations(ctx)
	if err != nil {
		return err
	}
	recByAccount := make(map[uuid.UUID]store.Reconciliation, len(recs))
	for _, r := range recs {
		recByAccount[r.AccountID] = r
	}
	// An ended account is continued by another and is never import due.
	expects := map[string]bool{}
	recBySlug := map[string]store.Reconciliation{}
	for _, a := range accounts {
		expects[a.Slug] = a.Feed != feedAPI && a.ExpectsImports && a.EndedOn == nil
		if r, ok := recByAccount[a.ID]; ok {
			recBySlug[a.Slug] = r
		}
	}
	for _, c := range coverage {
		// Investment child accounts only (coverage leaves platforms out), from the same gap the page
		// shows, so the alert and the display share one rule. Recorded as 0 as well as 1, so the alert
		// clears.
		if strings.HasPrefix(c.Source, "investment:") {
			p.m.ImportDue(ctx, c.AccountSlug, slices.ContainsFunc(c.Gaps, func(g store.Gap) bool { return g.Reason == store.GapImportDue }))
		}
		if c.ReconciliationState == store.StateBalancesOnly {
			continue
		}
		p.m.ReconciliationMismatch(ctx, c.AccountSlug, c.ReconciliationState == store.StateMismatch)
		rec, hasRec := recBySlug[c.AccountSlug]
		p.m.ReconciliationOverdue(ctx, c.AccountSlug, mismatchOverdue(c, rec, hasRec, p.now(), p.loc))
		// The same date the view's "import due" rule uses, so the alert and the page agree.
		if expects[c.AccountSlug] && c.LatestStatementDate != nil {
			p.m.ImportLast(ctx, c.AccountSlug, *c.LatestStatementDate)
		}
	}
	return nil
}
