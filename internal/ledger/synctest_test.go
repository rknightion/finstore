package ledger

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"pgregory.net/rapid"

	"github.com/rknightion/finstore/internal/semconv"
	"github.com/rknightion/finstore/internal/store"
)

// fakeRow implements pgx.Row for deterministic in-bubble tests without external I/O.
type fakeRow struct {
	scan func(dest ...any) error
}

func (r fakeRow) Scan(dest ...any) error { return r.scan(dest...) }

// emptyRows implements pgx.Rows returning zero rows.
type emptyRows struct {
	pgx.Rows
}

func (emptyRows) Close()                        {}
func (emptyRows) Err() error                    { return nil }
func (emptyRows) Next() bool                    { return false }
func (emptyRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }

// fakeTx implements pgx.Tx in memory so CreateCoreNext runs inside a synctest bubble.
type fakeTx struct {
	pgx.Tx
	db *fakeDBTX
}

func (t *fakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return t.db.Exec(ctx, sql, args...)
}

func (t *fakeTx) Commit(ctx context.Context) error   { return ctx.Err() }
func (t *fakeTx) Rollback(ctx context.Context) error { return nil }

// fakeDBTX implements store.DBTX in-process so CatchUp and Renormalise execute deterministically
// inside testing/synctest bubbles with zero network or subprocess I/O.
type fakeDBTX struct {
	liveRev       int
	zone          *string
	queryDelay    time.Duration
	coreNextDelay time.Duration
	inCoreNext    bool
	dropErr       error
	dropCalled    bool
	dropCtxErr    error
	dropCalledAt  time.Time
}

func sleepOrCancel(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (db *fakeDBTX) Exec(ctx context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if db.inCoreNext && strings.Contains(sql, "DROP SCHEMA IF EXISTS core_next") {
		db.dropCalled = true
		db.dropCtxErr = ctx.Err()
		db.dropCalledAt = time.Now()
		if db.dropErr != nil {
			return pgconn.CommandTag{}, db.dropErr
		}
	}
	return pgconn.CommandTag{}, ctx.Err()
}

func (db *fakeDBTX) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	if err := sleepOrCancel(ctx, db.queryDelay); err != nil {
		return nil, err
	}
	return emptyRows{}, nil
}

func (db *fakeDBTX) QueryRow(ctx context.Context, sql string, _ ...any) pgx.Row {
	if strings.Contains(sql, "core_next.projection_state") {
		db.inCoreNext = true
		return fakeRow{scan: func(dest ...any) error {
			if err := sleepOrCancel(ctx, db.coreNextDelay); err != nil {
				return err
			}
			*(dest[0].(*int64)) = 0
			*(dest[1].(*int)) = NormaliserRev
			*(dest[2].(**string)) = db.zone
			return nil
		}}
	}
	if strings.Contains(sql, "projection_state") {
		return fakeRow{scan: func(dest ...any) error {
			if err := sleepOrCancel(ctx, db.queryDelay); err != nil {
				return err
			}
			*(dest[0].(*int64)) = 0
			*(dest[1].(*int)) = db.liveRev
			*(dest[2].(**string)) = db.zone
			return nil
		}}
	}
	return fakeRow{scan: func(_ ...any) error { return errors.New("unexpected query") }}
}

func (db *fakeDBTX) Begin(ctx context.Context) (pgx.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &fakeTx{db: db}, nil
}

// CatchUp honours context deadlines and records exact batch span durations under a virtual clock
// without sleeping in real wall-clock time.
func TestSynctestCatchUpSpanDurationAndDeadline(t *testing.T) {
	utc := "UTC"

	t.Run("deadline exceeded fails span at exact virtual timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

			l := New(nil, nil, time.UTC, nil, tp.Tracer("test"))
			db := &fakeDBTX{liveRev: NormaliserRev, zone: &utc, queryDelay: 10 * time.Second}

			const timeout = 5 * time.Second
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()

			_, err := l.CatchUp(ctx, db, store.SchemaCore)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("CatchUp err = %v, want context.DeadlineExceeded", err)
			}
			if got := time.Since(start); got != timeout {
				t.Fatalf("virtual elapsed = %v, want %v", got, timeout)
			}
			ended := rec.Ended()
			if len(ended) != 1 {
				t.Fatalf("ended spans = %d, want 1", len(ended))
			}
			span := ended[0]
			if span.Name() != semconv.SpanLedgerCatchUp {
				t.Fatalf("span name = %q, want %q", span.Name(), semconv.SpanLedgerCatchUp)
			}
			if d := span.EndTime().Sub(span.StartTime()); d != timeout {
				t.Fatalf("span duration = %v, want %v", d, timeout)
			}
			if span.Status().Code != codes.Error || span.Status().Description != "error" {
				t.Fatalf("span status = %+v, want Error(\"error\")", span.Status())
			}
		})
	})

	t.Run("successful catch-up records exact virtual duration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

			l := New(nil, nil, time.UTC, nil, tp.Tracer("test"))
			// QueryRow and Query each sleep 1500ms -> 3s total virtual duration.
			db := &fakeDBTX{liveRev: NormaliserRev, zone: &utc, queryDelay: 1500 * time.Millisecond}

			stats, err := l.CatchUp(t.Context(), db, store.SchemaCore)
			if err != nil {
				t.Fatalf("CatchUp unexpected error: %v", err)
			}
			if stats.RowsProcessed != 0 {
				t.Fatalf("RowsProcessed = %d, want 0", stats.RowsProcessed)
			}
			const wantDur = 3 * time.Second
			if got := time.Since(start); got != wantDur {
				t.Fatalf("virtual elapsed = %v, want %v", got, wantDur)
			}
			ended := rec.Ended()
			if len(ended) != 1 || ended[0].EndTime().Sub(ended[0].StartTime()) != wantDur || ended[0].Status().Code != codes.Unset {
				t.Fatalf("ended span = %+v, want 1 unset span of %v", ended, wantDur)
			}
		})
	})
}

// When Renormalise times out while catching up core_next, cleanup drops core_next with
// context.WithoutCancel so the cancelled parent context cannot abort cleanup, and joins any
// cleanup failure onto the returned error.
func TestSynctestRenormaliseCleanupAfterTimeout(t *testing.T) {
	utc := "UTC"

	t.Run("drop runs with uncanceled context after core_next timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			l := New(nil, nil, time.UTC, nil, nil)
			// liveRev != NormaliserRev skips live CatchUp so only CreateCoreNext + core_next CatchUp run.
			db := &fakeDBTX{liveRev: NormaliserRev - 1, zone: &utc, coreNextDelay: 10 * time.Second}

			const timeout = 2 * time.Second
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()

			_, err := l.Renormalise(ctx, db, false)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Renormalise err = %v, want context.DeadlineExceeded", err)
			}
			if !db.dropCalled {
				t.Fatal("DropCoreNext was not called after core_next catch-up timeout")
			}
			if db.dropCtxErr != nil {
				t.Fatalf("DropCoreNext received cancelled context: %v", db.dropCtxErr)
			}
			if got := db.dropCalledAt.Sub(start); got != timeout {
				t.Fatalf("DropCoreNext called at +%v, want +%v", got, timeout)
			}
		})
	})

	t.Run("drop failure is joined with timeout error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			errDrop := errors.New("drop failed")
			l := New(nil, nil, time.UTC, nil, nil)
			db := &fakeDBTX{liveRev: NormaliserRev - 1, zone: &utc, coreNextDelay: 10 * time.Second, dropErr: errDrop}

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			_, err := l.Renormalise(ctx, db, false)
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errDrop) {
				t.Fatalf("Renormalise err = %v, want both DeadlineExceeded and drop error", err)
			}
		})
	})
}

// Reconciliation timestamp transitions and calendar-day boundary logic depend strictly on explicit
// event/check instants, never on wall-clock time advancing between evaluations.
func TestSynctestReconciliationTimestampsAndCalendarBoundaries(t *testing.T) {

	t.Run("investmentOutcome and evaluate/recheck track virtual check instants", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now() // 2000-01-01T00:00:00Z
			through := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)

			var rec store.Reconciliation
			investmentOutcome{checked: true, pass: true, diff: 0, through: through}.apply(&rec, t0)
			if rec.LastCheckAt == nil || !rec.LastCheckAt.Equal(t0) || rec.LastPassAt == nil || !rec.LastPassAt.Equal(t0) ||
				rec.LastCheckOK == nil || !*rec.LastCheckOK || rec.BreakCount != 0 {
				t.Fatalf("after pass at t0: %+v", rec)
			}

			time.Sleep(time.Hour)
			t1 := time.Now()
			investmentOutcome{checked: true, pass: false, diff: -250}.apply(&rec, t1)
			if !rec.LastCheckAt.Equal(t1) || !rec.LastPassAt.Equal(t0) || *rec.LastCheckOK || *rec.LastDiffMinor != -250 || rec.BreakCount != 1 {
				t.Fatalf("after fail at t1: %+v (want LastPassAt preserved at %v)", rec, t0)
			}

			time.Sleep(time.Hour)
			t2 := time.Now()
			investmentOutcome{checked: false}.apply(&rec, t2)
			if rec.LastCheckAt != nil || rec.LastPassAt != nil || rec.LastCheckOK != nil || rec.LastDiffMinor != nil || rec.ReconciledThrough != nil || rec.BreakCount != 0 {
				t.Fatalf("after unchecked at t2: %+v", rec)
			}

			// evaluate and recheck preserve LastPassAt on failure and advance it on pass.
			zero := int64(0)
			nonzero := int64(42)
			apiRec := store.Reconciliation{Method: methodMonzoAbsolute, LastCheckAt: &t0, LastDiffMinor: &zero}
			evaluate(&apiRec)
			if apiRec.LastPassAt == nil || !apiRec.LastPassAt.Equal(t0) || !*apiRec.LastCheckOK {
				t.Fatalf("evaluate pass: %+v", apiRec)
			}
			apiRec.LastCheckAt = &t1
			apiRec.LastDiffMinor = &nonzero
			evaluate(&apiRec)
			if *apiRec.LastCheckOK || !apiRec.LastPassAt.Equal(t0) {
				t.Fatalf("evaluate fail moved LastPassAt: %+v", apiRec)
			}
			fileRec := store.Reconciliation{Method: methodFileContinuity, LastCheckAt: &t2, BreakCount: 0}
			recheck(&fileRec)
			if fileRec.LastCheckOK == nil || !*fileRec.LastCheckOK || !fileRec.LastPassAt.Equal(t2) {
				t.Fatalf("recheck file pass: %+v", fileRec)
			}
			noCheck := store.Reconciliation{Method: methodFileContinuity}
			recheck(&noCheck)
			if noCheck.LastCheckOK != nil {
				t.Fatalf("recheck with nil LastCheckAt set LastCheckOK: %+v", noCheck)
			}
		})
	})

	t.Run("leap-year and wall-clock invariance via rapid.SyncTest", func(t *testing.T) {
		accID := uuid.MustParse("22222222-2222-5222-8222-222222222222")
		rapid.Check(t, func(rt *rapid.T) {
			rapid.SyncTest(rt, func(inner *rapid.T) {
				// Bubble clock starts at 2000-01-01 (leap year 2000 has Feb 29).
				leapEnd := time.Date(2000, time.February, 29, 0, 0, 0, 0, time.UTC)
				mar1 := time.Date(2000, time.March, 1, 0, 0, 0, 0, time.UTC)
				feb28 := time.Date(2000, time.February, 28, 0, 0, 0, 0, time.UTC)
				bal := rapid.Int64Range(-100_000, 100_000).Draw(inner, "bal")
				sleepHours := rapid.IntRange(1, 24*400).Draw(inner, "sleepHours")

				stmtsAbut := []store.Statement{
					{AccountID: accID, RawSeq: 1, FirstDate: time.Date(2000, time.February, 1, 0, 0, 0, 0, time.UTC), LastDate: leapEnd, OpeningMinor: bal, ClosingMinor: bal, ExactPeriod: true},
					{AccountID: accID, RawSeq: 2, FirstDate: mar1, LastDate: time.Date(2000, time.March, 31, 0, 0, 0, 0, time.UTC), OpeningMinor: bal, ClosingMinor: bal, ExactPeriod: true},
				}
				stmtsMissingLeapDay := []store.Statement{
					{AccountID: accID, RawSeq: 1, FirstDate: time.Date(2000, time.February, 1, 0, 0, 0, 0, time.UTC), LastDate: feb28, OpeningMinor: bal, ClosingMinor: bal, ExactPeriod: true},
					{AccountID: accID, RawSeq: 2, FirstDate: mar1, LastDate: time.Date(2000, time.March, 31, 0, 0, 0, 0, time.UTC), OpeningMinor: bal, ClosingMinor: bal, ExactPeriod: true},
				}

				gBefore, tBefore, _ := statementChains(orderStatements(stmtsAbut), nil, nil)
				// Advance the virtual wall clock arbitrarily; ledger projection must not depend on time.Now().
				time.Sleep(time.Duration(sleepHours) * time.Hour)
				gAfter, tAfter, _ := statementChains(orderStatements(stmtsAbut), nil, nil)

				if len(gBefore) != 0 || len(gAfter) != 0 || !tBefore.Equal(tAfter) {
					inner.Fatalf("leap-day abutting continuity varied or gapped: before=(%v,%v) after=(%v,%v)", gBefore, tBefore, gAfter, tAfter)
				}
				gMissing, _, _ := statementChains(orderStatements(stmtsMissingLeapDay), nil, nil)
				if len(gMissing) != 1 || gMissing[0].DiffMinor != 0 || !gMissing[0].AfterDate.Equal(feb28) || !gMissing[0].BeforeDate.Equal(mar1) {
					inner.Fatalf("missing leap day 2000-02-29 not detected as gap: %+v", gMissing)
				}
			})
		})
	})
}
