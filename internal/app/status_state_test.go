package app

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/semconv"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/telemetry"
	"github.com/rknightion/finstore/internal/testpg"
)

// stateRig is a migrated database, a status publisher whose clock the test sets, and the reader
// its gauges are collected from. The alerts read these gauges, so each test names the alert it
// serves.
type stateRig struct {
	t      *testing.T
	st     *store.Store
	now    time.Time
	reader *sdkmetric.ManualReader
	p      *statusPublisher
}

func newStateRig(t *testing.T, now time.Time) *stateRig {
	t.Helper()
	ctx := context.Background()
	super := testpg.Migrated(t, ledger.NormaliserRev)
	st, err := store.Open(ctx, testpg.UserURL(t, super, store.RoleApp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	reader := sdkmetric.NewManualReader()
	metrics, err := telemetry.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	r := &stateRig{t: t, st: st, now: now, reader: reader}
	r.p = &statusPublisher{st: st, m: metrics, log: slog.New(slog.DiscardHandler), now: func() time.Time { return r.now },
		sources: []string{"monzo", "truelayer:ob-lloyds", "truelayer:ob-monzo"}}
	return r
}

// status runs the once-a-minute job.
func (r *stateRig) status() {
	r.t.Helper()
	if err := r.p.run(context.Background()); err != nil {
		r.t.Fatalf("status job: %v", err)
	}
}

// run records a finished run.
func (r *stateRig) run(source, kind, outcome string, category *string, finished time.Time) {
	r.t.Helper()
	ctx := context.Background()
	id, err := store.StartRun(ctx, r.st.DB(), source, kind, finished.Add(-time.Minute))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := store.FinishRun(ctx, r.st.DB(), id, store.RunResult{FinishedAt: finished, Outcome: outcome, ErrorCategory: category}); err != nil {
		r.t.Fatal(err)
	}
}

// consent records a current active consent approved at approved.
func (r *stateRig) consent(source string, approved time.Time) {
	r.t.Helper()
	ctx := context.Background()
	q := r.st.DB()
	id, err := store.CreateConsent(ctx, q, source, approved.Add(-time.Minute))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := store.SetCurrentConsent(ctx, q, id); err != nil {
		r.t.Fatal(err)
	}
	expiry := approved.AddDate(0, 0, 90)
	if _, err := store.TransitionConsent(ctx, q, id, store.ConsentTransition{
		To: store.ConsentActive, At: approved, From: []string{store.ConsentAwaitingApproval}, ExpectedExpiryAt: &expiry,
	}); err != nil {
		r.t.Fatal(err)
	}
}

// attempt records a connect attempt that started at started and expired an hour later.
func (r *stateRig) attempt(source, label string, started time.Time) {
	r.t.Helper()
	hash := sha256.Sum256([]byte(label))
	if _, err := store.CreateConnectAttempt(context.Background(), r.st.DB(), source, hash[:], started, started.Add(time.Hour)); err != nil {
		r.t.Fatal(err)
	}
}

// gauge collects the metrics and returns the int64 gauge point with exactly attrs.
func (r *stateRig) gauge(name string, attrs map[string]string) (int64, bool) {
	r.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.reader.Collect(context.Background(), &rm); err != nil {
		r.t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok || m.Name != name {
				continue
			}
			for _, dp := range g.DataPoints {
				match := dp.Attributes.Len() == len(attrs)
				for k, v := range attrs {
					if got, _ := dp.Attributes.Value(attribute.Key(k)); got.AsString() != v {
						match = false
					}
				}
				if match {
					return dp.Value, true
				}
			}
		}
	}
	return 0, false
}

// points counts the gauge points a metric has, whatever their attributes.
func (r *stateRig) points(name string) int {
	r.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.reader.Collect(context.Background(), &rm); err != nil {
		r.t.Fatal(err)
	}
	n := 0
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == name {
				n += len(g.DataPoints)
			}
		}
	}
	return n
}

func (r *stateRig) want(name string, attrs map[string]string, v int64) {
	r.t.Helper()
	if got, ok := r.gauge(name, attrs); !ok || got != v {
		r.t.Errorf("%s%v = %d (present %v), want %d", name, attrs, got, ok, v)
	}
}

// Sync Run Not OK reads finstore.sync.last_run.ok: a partial run must read 0 on the next status
// run, a later ok run must read 1 again, and a failed capture or import run, which no alert
// covers, must publish nothing.
func TestStatusPublishesTheLatestRunOfEachKind(t *testing.T) {
	now := time.Date(2030, 4, 1, 12, 0, 0, 0, time.UTC)
	r := newStateRig(t, now)
	hourly := map[string]string{"source": "monzo", "kind": "hourly"}

	r.run("monzo", "hourly", "ok", nil, now.Add(-2*time.Hour))
	r.status()
	r.want(semconv.MetricSyncLastRunOK, hourly, 1)
	r.want(semconv.MetricSyncLastRunTime, hourly, now.Add(-2*time.Hour).Unix())

	timeout := "timeout"
	r.run("monzo", "hourly", "partial", &timeout, now.Add(-time.Hour))
	r.status()
	r.want(semconv.MetricSyncLastRunOK, hourly, 0)
	r.want(semconv.MetricSyncLastRunTime, hourly, now.Add(-time.Hour).Unix())

	r.run("monzo", "hourly", "ok", nil, now.Add(-time.Minute))
	r.status()
	r.want(semconv.MetricSyncLastRunOK, hourly, 1)

	// Serve stopping under a run (the deploy case) leaves the run recorded failed and cancelled. It
	// must not read as a failure: the previous result stands.
	cancelled := "cancelled"
	r.run("monzo", "hourly", "failed", &cancelled, now)
	r.status()
	r.want(semconv.MetricSyncLastRunOK, hourly, 1)
	r.want(semconv.MetricSyncLastRunTime, hourly, now.Add(-time.Minute).Unix())

	// A run that hit its own deadline is a real failure, unlike a shutdown: it reads 0.
	deadline := "timeout"
	r.run("monzo", "hourly", "failed", &deadline, now.Add(time.Second))
	r.status()
	r.want(semconv.MetricSyncLastRunOK, hourly, 0)
	r.want(semconv.MetricSyncLastRunTime, hourly, now.Add(time.Second).Unix())

	// An operator command that failed is not published, whatever its kind.
	r.run("halifax", "import", "failed", nil, now)
	r.run("capture", "capture", "failed", nil, now)
	r.status()
	if got, want := r.points(semconv.MetricSyncLastRunOK), 1; got != want {
		t.Errorf("last_run.ok has %d points, want %d (only monzo hourly): a capture or import run is published", got, want)
	}
	if _, ok := r.gauge(semconv.MetricSyncLastRunOK, map[string]string{"source": "capture", "kind": "capture"}); ok {
		t.Error("a failed capture run publishes last_run.ok")
	}
	if _, ok := r.gauge(semconv.MetricSyncLastRunOK, map[string]string{"source": "halifax", "kind": "import"}); ok {
		t.Error("a failed import run publishes last_run.ok")
	}
}

// Sync Rate Limited reads finstore.sync.last_rate_limited.time: a source with no rate-limited run
// publishes nothing, so the alert has no series for it.
func TestStatusPublishesWhenASourceWasLastRateLimited(t *testing.T) {
	now := time.Date(2030, 4, 1, 12, 0, 0, 0, time.UTC)
	r := newStateRig(t, now)
	limited, timeout := "rate_limited", "timeout"
	r.run("monzo", "hourly", "partial", &timeout, now.Add(-time.Hour))
	r.run("truelayer:ob-lloyds", "sync", "partial", &limited, now.Add(-3*time.Hour))
	r.status()

	r.want(semconv.MetricSyncLastRateLimitedTime, map[string]string{"source": "truelayer:ob-lloyds"}, now.Add(-3*time.Hour).Unix())
	if _, ok := r.gauge(semconv.MetricSyncLastRateLimitedTime, map[string]string{"source": "monzo"}); ok {
		t.Error("a source with no rate-limited run publishes last_rate_limited.time")
	}
	if got := r.points(semconv.MetricSyncLastRateLimitedTime); got != 1 {
		t.Errorf("last_rate_limited.time has %d points, want 1", got)
	}
}

// response stores a bank answer of one source and endpoint with the given status.
func (r *stateRig) response(source, endpoint string, status int, at time.Time) {
	r.t.Helper()
	ctx := context.Background()
	fid, err := store.InsertFetch(ctx, r.st.DB(), store.Fetch{Source: source, Kind: "sync", RunID: 1, StartedAt: at})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := store.InsertAPIResponse(ctx, r.st.DB(), store.APIResponse{FetchID: fid, Source: source, Endpoint: endpoint,
		Status: status, ContentType: "application/json", FetchedAt: at, Body: []byte(`{"results":[]}`)}); err != nil {
		r.t.Fatal(err)
	}
}

// The mandate read gauge comes from the stored answers, not from process memory: a fresh process
// (new metrics, new publisher) on the same database publishes the same value, a refused scheduled
// read (403) does not move it, and a connection that never had a successful read publishes nothing.
func TestStatusPublishesWhenMandatesWereLastReadAcrossARestart(t *testing.T) {
	now := time.Date(2030, 4, 1, 12, 0, 0, 0, time.UTC)
	r := newStateRig(t, now)
	const so, dd = "/data/v1/accounts/{id}/standing_orders", "/data/v1/accounts/{id}/direct_debits"
	lloyds := map[string]string{"source": "truelayer:ob-lloyds"}
	connect := now.Add(-30 * time.Hour)

	r.response("truelayer:ob-lloyds", so, 200, connect.Add(-time.Minute))
	r.response("truelayer:ob-lloyds", dd, 200, connect)
	// Scheduled syncs since the connect were refused, and another endpoint read fine.
	r.response("truelayer:ob-lloyds", so, 403, now.Add(-2*time.Hour))
	r.response("truelayer:ob-lloyds", dd, 403, now.Add(-time.Hour))
	r.response("truelayer:ob-lloyds", "/data/v1/accounts/{id}/balance", 200, now.Add(-time.Minute))
	// A connection that was only ever refused.
	r.response("truelayer:ob-monzo", so, 403, now.Add(-time.Hour))
	r.status()
	r.want(semconv.MetricTrueLayerMandatesLastReadTime, lloyds, connect.Unix())

	// Restart: nothing is carried over but the database.
	reader := sdkmetric.NewManualReader()
	metrics, err := telemetry.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	r2 := &stateRig{t: t, st: r.st, now: now, reader: reader}
	r2.p = &statusPublisher{st: r.st, m: metrics, log: slog.New(slog.DiscardHandler), now: func() time.Time { return now }, sources: r.p.sources}
	r2.status()
	r2.want(semconv.MetricTrueLayerMandatesLastReadTime, lloyds, connect.Unix())
	if got := r2.points(semconv.MetricTrueLayerMandatesLastReadTime); got != 1 {
		t.Errorf("mandates.last_read.time has %d points, want 1 (a refused-only connection publishes none)", got)
	}
}

// Connect Not Completed reads finstore.connect.unanswered: an attempt that expired unused within
// the last 24 hours reads 1, and one older than that reads 0.
func TestStatusPublishesConnectAttemptsThatExpiredUnused(t *testing.T) {
	now := time.Date(2030, 4, 1, 12, 0, 0, 0, time.UTC)
	r := newStateRig(t, now)
	r.attempt("monzo", "recent", now.Add(-3*time.Hour))
	r.attempt("truelayer:ob-lloyds", "old", now.Add(-30*time.Hour))
	// An attempt still open (its hour has not passed) is not expired and is not counted.
	r.attempt("truelayer:ob-monzo", "open", now.Add(-10*time.Minute))
	r.status()

	r.want(semconv.MetricConnectUnanswered, map[string]string{"source": "monzo"}, 1)
	r.want(semconv.MetricConnectUnanswered, map[string]string{"source": "truelayer:ob-lloyds"}, 0)
	r.want(semconv.MetricConnectUnanswered, map[string]string{"source": "truelayer:ob-monzo"}, 0)

	// A day later the recent attempt has aged out and the gauge reads 0 again.
	r.now = now.Add(22 * time.Hour)
	r.status()
	r.want(semconv.MetricConnectUnanswered, map[string]string{"source": "monzo"}, 0)
}

// History Missing reads finstore.consent.history_ok: an active consent with no ok connect or
// backfill run since its approval reads 0, and an ok one makes it 1.
func TestStatusPublishesWhetherTheCurrentConsentHasItsHistory(t *testing.T) {
	now := time.Date(2030, 4, 1, 12, 0, 0, 0, time.UTC)
	r := newStateRig(t, now)
	approved := now.Add(-48 * time.Hour)
	r.consent("truelayer:ob-lloyds", approved)
	r.consent("monzo", approved)
	// Monzo's backfill ended ok, but for the consent before this one.
	r.run("monzo", "backfill", "ok", nil, approved.Add(-24*time.Hour))
	// Lloyds' connect ended partial.
	r.run("truelayer:ob-lloyds", "connect", "partial", nil, approved.Add(time.Minute))
	r.status()

	r.want(semconv.MetricConsentHistoryOK, map[string]string{"source": "truelayer:ob-lloyds"}, 0)
	r.want(semconv.MetricConsentHistoryOK, map[string]string{"source": "monzo"}, 0)

	r.run("monzo", "backfill", "ok", nil, approved.Add(5*time.Minute))
	r.status()
	r.want(semconv.MetricConsentHistoryOK, map[string]string{"source": "monzo"}, 1)
	r.want(semconv.MetricConsentHistoryOK, map[string]string{"source": "truelayer:ob-lloyds"}, 0)
}

// A source that drops out of the history query keeps no series. A consent that is lost, expired or
// replaced is no longer active and current, so its source reports no history_ok: a 0 left at its
// last value would keep History Missing firing beside Consent Lost until serve restarted. The
// series comes back when a new consent is active.
func TestStatusDropsTheHistorySeriesOfASourceWithNoActiveConsent(t *testing.T) {
	now := time.Date(2030, 4, 1, 12, 0, 0, 0, time.UTC)
	r := newStateRig(t, now)
	ctx := context.Background()
	approved := now.Add(-48 * time.Hour)
	lloyds, monzo := map[string]string{"source": "truelayer:ob-lloyds"}, map[string]string{"source": "monzo"}
	r.consent("truelayer:ob-lloyds", approved)
	r.consent("monzo", approved)
	limitedAt := now.Add(-time.Hour)
	r.run("truelayer:ob-lloyds", "sync", "partial", new("rate_limited"), limitedAt)
	r.status()
	r.want(semconv.MetricConsentHistoryOK, lloyds, 0)
	r.want(semconv.MetricConsentHistoryOK, monzo, 0)

	// Lloyds' consent is lost; Monzo's is replaced by one still awaiting its approval.
	cur, err := store.CurrentConsent(ctx, r.st.DB(), "truelayer:ob-lloyds")
	if err != nil {
		t.Fatal(err)
	}
	reason := "access_denied"
	if _, err := store.TransitionConsent(ctx, r.st.DB(), cur.ID, store.ConsentTransition{
		To: store.ConsentLost, At: now, From: []string{store.ConsentActive}, Reason: &reason}); err != nil {
		t.Fatal(err)
	}
	next, err := store.CreateConsent(ctx, r.st.DB(), "monzo", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetCurrentConsent(ctx, r.st.DB(), next); err != nil {
		t.Fatal(err)
	}
	r.status()
	if _, ok := r.gauge(semconv.MetricConsentHistoryOK, lloyds); ok {
		t.Error("a source whose consent is lost still reports history_ok")
	}
	if _, ok := r.gauge(semconv.MetricConsentHistoryOK, monzo); ok {
		t.Error("a source whose consent was replaced by one not yet active still reports history_ok")
	}
	if got := r.points(semconv.MetricConsentHistoryOK); got != 0 {
		t.Errorf("history_ok has %d points, want none", got)
	}
	// A configured source's last rate-limit time describes a run, not its current consent.
	r.want(semconv.MetricSyncLastRateLimitedTime, lloyds, limitedAt.Unix())

	// A new consent that is active reports again.
	r.consent("truelayer:ob-lloyds", now)
	r.status()
	r.want(semconv.MetricConsentHistoryOK, lloyds, 0)
}

// A source retired from the configuration keeps its rows, but the job's run and connect-attempt
// gauges must only report configured sources.
func TestStatusIgnoresASourceRetiredFromTheConfiguration(t *testing.T) {
	now := time.Date(2030, 4, 1, 12, 0, 0, 0, time.UTC)
	r := newStateRig(t, now)
	const retired = "truelayer:ob-monzo"
	configuredAttrs, retiredAttrs := map[string]string{"source": "monzo"}, map[string]string{"source": retired}
	approved, limitedAt := now.Add(-24*time.Hour), now.Add(-2*time.Hour)
	r.consent("monzo", approved)
	r.consent(retired, approved)
	r.run("monzo", "backfill", "ok", nil, approved.Add(time.Minute))
	r.run("monzo", "hourly", "partial", new("rate_limited"), limitedAt)
	r.run("monzo", "hourly", "ok", nil, now.Add(-time.Hour))
	r.run(retired, "sync", "failed", new("rate_limited"), now.Add(-time.Hour))
	r.attempt(retired, "retired unused", now.Add(-3*time.Hour))
	r.attempt("monzo", "configured unused", now.Add(-3*time.Hour))

	// TrueLayer's Monzo connection has been removed from the configuration before serve starts.
	r.p.sources = []string{"monzo", "truelayer:ob-lloyds"}
	r.status()
	r.want(semconv.MetricSyncLastRunOK, map[string]string{"source": "monzo", "kind": "hourly"}, 1)
	if _, ok := r.gauge(semconv.MetricSyncLastRunOK, map[string]string{"source": retired, "kind": "sync"}); ok {
		t.Error("a retired source still publishes last_run.ok, so Sync Run Not OK fires for ever")
	}
	r.want(semconv.MetricConnectUnanswered, configuredAttrs, 1)
	if _, ok := r.gauge(semconv.MetricConnectUnanswered, retiredAttrs); ok {
		t.Error("a retired source still publishes connect.unanswered")
	}
	r.want(semconv.MetricConsentHistoryOK, configuredAttrs, 1)
	if _, ok := r.gauge(semconv.MetricConsentHistoryOK, retiredAttrs); ok {
		t.Error("a retired source still publishes history_ok")
	}
	r.want(semconv.MetricSyncLastRateLimitedTime, configuredAttrs, limitedAt.Unix())
	if _, ok := r.gauge(semconv.MetricSyncLastRateLimitedTime, retiredAttrs); ok {
		t.Error("a retired source still publishes last_rate_limited.time")
	}

	// The historical SQL view still reports the retired source's consent and run outcome.
	rows, err := store.SyncStatus(context.Background(), r.st.DB())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(rows, func(row store.SyncStatusRow) bool {
		return row.Source == retired && row.ConsentState != nil && *row.ConsentState == store.ConsentActive &&
			row.LastRunOutcome != nil && *row.LastRunOutcome == "failed"
	}) {
		t.Error("sync_status does not show the retired source's active consent and failed run")
	}
}
