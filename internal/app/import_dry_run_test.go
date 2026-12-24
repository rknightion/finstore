package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/rknightion/finstore/internal/config"
	"github.com/rknightion/finstore/internal/importer"
	"github.com/rknightion/finstore/internal/importer/importertest"
	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/testpg"
)

type dbSnapshot struct {
	importFiles       int
	runs              int
	accounts          int
	statements        int
	transactions      int
	balances          int
	reconciliations   int
	investmentImports int
	investmentEvents  int
	holdings          int
	valuations        int
	lastSeq           int64
}

func takeDBSnapshot(t *testing.T, ctx context.Context, st *store.Store) dbSnapshot {
	t.Helper()
	var s dbSnapshot
	err := st.DB().QueryRow(ctx, `SELECT
		(SELECT count(*) FROM raw.import_file),
		(SELECT count(*) FROM sync.run),
		(SELECT count(*) FROM core.account),
		(SELECT count(*) FROM core.statement),
		(SELECT count(*) FROM core.transaction),
		(SELECT count(*) FROM core.balance_snapshot),
		(SELECT count(*) FROM core.reconciliation),
		(SELECT count(*) FROM core.investment_import),
		(SELECT count(*) FROM core.investment_event),
		(SELECT count(*) FROM core.holding_snapshot),
		(SELECT count(*) FROM core.valuation),
		(SELECT last_seq FROM core.projection_state)`).Scan(
		&s.importFiles,
		&s.runs,
		&s.accounts,
		&s.statements,
		&s.transactions,
		&s.balances,
		&s.reconciliations,
		&s.investmentImports,
		&s.investmentEvents,
		&s.holdings,
		&s.valuations,
		&s.lastSeq,
	)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestImportDryRun(t *testing.T) {
	ctx := context.Background()
	super := testpg.Migrated(t, ledger.NormaliserRev)
	env := map[string]string{
		config.EnvSuperuserDatabaseURL: super,
		config.EnvOwnerDatabaseURL:     testpg.UserURL(t, super, store.RoleOwner),
		config.EnvDatabaseURL:          testpg.UserURL(t, super, store.RoleApp),
		config.EnvOwnerPassword:        "owner-password",
		config.EnvAppPassword:          "app-password",
	}
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	runCmd := func(stdin string, fn func(context.Context, Env) int) (int, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := fn(ctx, Env{Cfg: cfg, Stdin: strings.NewReader(stdin), Stdout: &stdout, Stderr: &stderr})
		return code, stdout.String(), stderr.String()
	}

	for _, spec := range []AccountSpec{
		{Slug: "bank-joint", Type: "joint", Currency: "GBP", Name: "Made-up Joint", ExpectsImports: true},
		{Slug: "pf-avi", Type: "platform", Provider: "aviva", Currency: "GBP", Name: "Made-up Aviva", ExpectsImports: true},
	} {
		if code, _, stderr := runCmd("", func(ctx context.Context, e Env) int { return AccountAdd(ctx, e, spec) }); code != ExitOK {
			t.Fatalf("account add %s exit %d: %s", spec.Slug, code, stderr)
		}
	}

	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// AC1 & AC3 (bank file): dry run exits 0 with preview counts and stores nothing;
	// a real import afterwards reports the same counts.
	month := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	pdfBuilder := importertest.New(100000, []importertest.Row{
		{Date: "02 Jan 30", Desc: "MADE-UP SHOP", Type: "DEB", Out: 1250},
		{Date: "09 Jan 30", Desc: "MADE-UP EMPLOYER", Type: "FPI", In: 250000},
		{Date: "20 Jan 30", Desc: "MADE-UP UTILITY", Type: "DD", Out: 4599},
	})
	pdfBuilder.Start, pdfBuilder.End = month, month.AddDate(0, 1, -1)
	validBankBody := string(pdfBuilder.PDF())

	beforeBank := takeDBSnapshot(t, ctx, st)
	code, dryOut, dryErr := runCmd(validBankBody, func(ctx context.Context, e Env) int {
		return ImportDryRun(ctx, e, "bank-joint", FormatHalifaxPDF, "statement.pdf")
	})
	if code != ExitOK || dryErr != "" {
		t.Fatalf("bank dry-run exit %d, stdout %q, stderr %q", code, dryOut, dryErr)
	}
	if !strings.Contains(dryOut, "3 new transactions, 0 changed") {
		t.Fatalf("bank dry-run output %q lacks expected preview counts", dryOut)
	}
	if afterBankDry := takeDBSnapshot(t, ctx, st); afterBankDry != beforeBank {
		t.Fatalf("bank dry-run mutated database: got %+v, want %+v", afterBankDry, beforeBank)
	}

	code, liveOut, liveErr := runCmd(validBankBody, func(ctx context.Context, e Env) int {
		return Import(ctx, e, "bank-joint", FormatHalifaxPDF, "statement.pdf")
	})
	if code != ExitOK || liveErr != "" {
		t.Fatalf("bank live import exit %d, stdout %q, stderr %q", code, liveOut, liveErr)
	}
	if !strings.Contains(liveOut, "3 new transactions, 0 changed") {
		t.Fatalf("bank live output %q does not match dry-run counts (%q)", liveOut, dryOut)
	}
	afterBankLive := takeDBSnapshot(t, ctx, st)
	if afterBankLive.importFiles != beforeBank.importFiles+1 || afterBankLive.statements != beforeBank.statements+1 || afterBankLive.transactions != beforeBank.transactions+3 {
		t.Fatalf("bank live import did not persist expected rows: before=%+v after=%+v", beforeBank, afterBankLive)
	}

	// AC1 & AC3 (investment file): dry run exits 0 with preview counts and stores nothing;
	// a real import afterwards reports the same counts.
	validInvBody := `{
		"schema_version": 1,
		"captured_at": "2030-02-01T12:00:00Z",
		"as_of": "2030-02-01",
		"plan_ref": "PLAN00001234",
		"total_value": "1234.50",
		"funds": [{"name": "Example Growth Fund", "units": "1000.0000", "price": "1.2345", "value": "1234.50", "allocation_percent": "100"}],
		"contributions_complete": true,
		"contributions_total": "1000.00",
		"contributions": [{"date": "2030-01-05", "type": "Regular", "payer": "employer", "gross": "1000.00"}],
		"value_history": [{"date": "2030-01-05", "contributions_to_date": "1000.00", "value": "1100.00"}]
	}`
	beforeInv := takeDBSnapshot(t, ctx, st)
	code, dryOut, dryErr = runCmd(validInvBody, func(ctx context.Context, e Env) int {
		return ImportDryRun(ctx, e, "pf-avi", string(importer.FormatAvivaCapture), "capture.json")
	})
	if code != ExitOK || dryErr != "" {
		t.Fatalf("investment dry-run exit %d, stdout %q, stderr %q", code, dryOut, dryErr)
	}
	if !strings.Contains(dryOut, "3 rows") {
		t.Fatalf("investment dry-run output %q lacks expected preview counts", dryOut)
	}
	if afterInvDry := takeDBSnapshot(t, ctx, st); afterInvDry != beforeInv {
		t.Fatalf("investment dry-run mutated database: got %+v, want %+v", afterInvDry, beforeInv)
	}

	code, liveOut, liveErr = runCmd(validInvBody, func(ctx context.Context, e Env) int {
		return Import(ctx, e, "pf-avi", string(importer.FormatAvivaCapture), "capture.json")
	})
	if code != ExitOK || liveErr != "" {
		t.Fatalf("investment live import exit %d, stdout %q, stderr %q", code, liveOut, liveErr)
	}
	if !strings.Contains(liveOut, "3 rows") {
		t.Fatalf("investment live output %q does not match dry-run counts (%q)", liveOut, dryOut)
	}
	afterInvLive := takeDBSnapshot(t, ctx, st)
	if afterInvLive.importFiles != beforeInv.importFiles+1 || afterInvLive.investmentImports != beforeInv.investmentImports+1 || afterInvLive.accounts != beforeInv.accounts+1 {
		t.Fatalf("investment live import did not persist expected rows: before=%+v after=%+v", beforeInv, afterInvLive)
	}

	// AC2 & AC4: a failing file under --dry-run exits 2 and stores nothing; running the same file
	// live afterwards is a first attempt (not rejected_before), and the live rejection keeps the file.
	failingCSV := strings.Join([]string{
		"date,type,amount,balance_after,description",
		"2030-02-01,PAY,10.00,10.00,made-up",
		"2030-02-02,PAY,10.00,25.00,made-up",
	}, "\n")
	beforeFail := takeDBSnapshot(t, ctx, st)
	code, dryOut, dryErr = runCmd(failingCSV, func(ctx context.Context, e Env) int {
		return ImportDryRun(ctx, e, "bank-joint", FormatManualCSV, "broken.csv")
	})
	if code != ExitRejected || dryOut != "" {
		t.Fatalf("failing dry-run exit %d, stdout %q, stderr %q", code, dryOut, dryErr)
	}
	if !strings.Contains(dryErr, "running-balance check failed at row 2") || strings.Contains(dryErr, "The file itself is kept.") {
		t.Fatalf("failing dry-run stderr %q unexpected", dryErr)
	}
	if afterFailDry := takeDBSnapshot(t, ctx, st); afterFailDry != beforeFail {
		t.Fatalf("failing dry-run mutated database: got %+v, want %+v", afterFailDry, beforeFail)
	}

	// Now run the exact same failing file live: must be a first attempt (check_failed, not rejected_before)
	// and must keep the file in raw.import_file.
	code, liveOut, liveErr = runCmd(failingCSV, func(ctx context.Context, e Env) int {
		return Import(ctx, e, "bank-joint", FormatManualCSV, "broken.csv")
	})
	if code != ExitRejected || liveOut != "" {
		t.Fatalf("failing live import exit %d, stdout %q, stderr %q", code, liveOut, liveErr)
	}
	if strings.Contains(liveErr, "given before and rejected") || !strings.Contains(liveErr, "The file itself is kept.") {
		t.Fatalf("failing live stderr %q: expected first-attempt rejection keeping file", liveErr)
	}
	var outcome, category string
	if err := st.DB().QueryRow(ctx, `SELECT outcome, error_category FROM sync.run WHERE kind = 'import' ORDER BY id DESC LIMIT 1`).Scan(&outcome, &category); err != nil {
		t.Fatal(err)
	}
	if outcome != "failed" || category != "check_failed" {
		t.Fatalf("live rejection run outcome=%q error_category=%q, want failed check_failed", outcome, category)
	}
	afterFailLive := takeDBSnapshot(t, ctx, st)
	if afterFailLive.importFiles != beforeFail.importFiles+1 {
		t.Fatalf("live rejection did not keep file: importFiles=%d, want %d", afterFailLive.importFiles, beforeFail.importFiles+1)
	}
	sum := sha256.Sum256([]byte(failingCSV))
	var storedCount int
	if err := st.DB().QueryRow(ctx, `SELECT count(*) FROM raw.import_file WHERE account_slug = 'bank-joint' AND format = $1 AND sha256 = $2`,
		FormatManualCSV, sum[:]).Scan(&storedCount); err != nil || storedCount != 1 {
		t.Fatalf("stored rejected file count = %d, err = %v, want 1", storedCount, err)
	}

	// AC2 (investment file): failing investment file under --dry-run exits 2 and stores nothing;
	// running it live afterwards is a first attempt (check_failed, not rejected_before).
	failingInvBody := `{
		"schema_version": 1,
		"captured_at": "2030-03-01T12:00:00Z",
		"as_of": "2030-03-01",
		"plan_ref": "PLAN00001234",
		"total_value": "100.00",
		"funds": [{"name": "Example Growth Fund", "units": "10", "price": "10.00", "value": "90.00", "allocation_percent": "100"}],
		"contributions_complete": true,
		"contributions_total": "0.00",
		"contributions": [],
		"value_history": []
	}`
	beforeInvFail := takeDBSnapshot(t, ctx, st)
	code, dryOut, dryErr = runCmd(failingInvBody, func(ctx context.Context, e Env) int {
		return ImportDryRun(ctx, e, "pf-avi", string(importer.FormatAvivaCapture), "bad-capture.json")
	})
	if code != ExitRejected || dryOut != "" || !strings.Contains(dryErr, "aviva-value check failed at row 1") {
		t.Fatalf("failing investment dry-run exit %d, stdout %q, stderr %q", code, dryOut, dryErr)
	}
	if afterInvFailDry := takeDBSnapshot(t, ctx, st); afterInvFailDry != beforeInvFail {
		t.Fatalf("failing investment dry-run mutated database: got %+v, want %+v", afterInvFailDry, beforeInvFail)
	}
	code, liveOut, liveErr = runCmd(failingInvBody, func(ctx context.Context, e Env) int {
		return Import(ctx, e, "pf-avi", string(importer.FormatAvivaCapture), "bad-capture.json")
	})
	if code != ExitRejected || liveOut != "" || strings.Contains(liveErr, "given before and rejected") {
		t.Fatalf("failing investment live import exit %d, stdout %q, stderr %q", code, liveOut, liveErr)
	}
	if err := st.DB().QueryRow(ctx, `SELECT outcome, error_category FROM sync.run WHERE kind = 'import' ORDER BY id DESC LIMIT 1`).Scan(&outcome, &category); err != nil {
		t.Fatal(err)
	}
	if outcome != "failed" || category != "check_failed" {
		t.Fatalf("live investment rejection run outcome=%q error_category=%q, want failed check_failed", outcome, category)
	}
}
