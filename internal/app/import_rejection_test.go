package app

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/rknightion/finstore/internal/config"
	"github.com/rknightion/finstore/internal/importer"
	"github.com/rknightion/finstore/internal/importer/importertest"
	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/telemetry/telemetrytest"
	"github.com/rknightion/finstore/internal/testpg"
)

// A rejected import says why, to the operator in words and on the run record as a fixed category,
// and never with anything from the file. Each reason has its own words: a test of the exit code
// alone would pass if every rejection read the same.
func TestRejectedImportReportsItsReason(t *testing.T) {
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
	// command runs fn and returns its exit code and what it wrote to standard error.
	command := func(stdin string, fn func(context.Context, Env) int) (int, string) {
		t.Helper()
		var stderr bytes.Buffer
		code := fn(ctx, Env{Cfg: cfg, Stdin: strings.NewReader(stdin), Stdout: io.Discard, Stderr: &stderr})
		return code, stderr.String()
	}
	for _, fn := range []func(context.Context, Env) int{
		func(ctx context.Context, e Env) int {
			return AccountAdd(ctx, e, AccountSpec{Slug: "bank-joint", Type: "joint", Currency: "GBP", Name: "made-up", ExpectsImports: true})
		},
	} {
		if code, stderr := command("", fn); code != ExitOK {
			t.Fatalf("setup exit %d: %s", code, stderr)
		}
	}
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// lastRun is the outcome and error category of the newest import run.
	lastRun := func() (outcome string, category *string) {
		t.Helper()
		err := st.DB().QueryRow(ctx, `SELECT outcome, error_category FROM sync.run WHERE kind = 'import' ORDER BY id DESC LIMIT 1`).
			Scan(&outcome, &category)
		if err != nil {
			t.Fatal(err)
		}
		return outcome, category
	}
	importFile := func(format, body string) (int, string) {
		return command(body, func(ctx context.Context, e Env) int { return Import(ctx, e, "bank-joint", format, "made-up") })
	}

	rows := []importertest.Row{{Date: "03 Jan 30", Desc: "MADE-UP EMPLOYER", Type: "FPI", In: 123456}}
	good := importertest.New(100000, rows)
	if code, stderr := importFile(FormatHalifaxPDF, string(good.PDF())); code != ExitOK {
		t.Fatalf("a sound statement: exit %d: %s", code, stderr)
	}

	for _, tc := range []struct {
		name         string
		format, body string
		category     string
		words        string
	}{
		{
			name: "a statement whose balances do not follow", format: FormatManualCSV, category: "check_failed",
			body:  "date,type,amount,balance_after,description\n2030-02-01,PAY,10.00,10.00,made-up\n2030-02-02,PAY,10.00,25.00,made-up\n",
			words: "the file could not be read as this format, or failed one of its checks",
		},
		{
			name: "a statement of another account", format: FormatHalifaxPDF, category: "account_mismatch",
			body: func() string {
				other := importertest.New(100000, []importertest.Row{{Date: "04 Jan 30", Desc: "MADE-UP SHOP", Type: "DEB", Out: 1250}})
				other.Account = "99999999"
				return string(other.PDF())
			}(),
			words: "the sort code and account number in the file are not the ones in the statements already imported",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr := importFile(tc.format, tc.body)
			if code != ExitRejected {
				t.Fatalf("exit %d, want %d: %s", code, ExitRejected, stderr)
			}
			if want := "rejected: " + tc.words; !strings.Contains(stderr, want) {
				t.Errorf("stderr %q does not say %q", stderr, want)
			}
			if outcome, category := lastRun(); outcome != "failed" || category == nil || *category != tc.category {
				t.Errorf("run outcome %q, category %v, want failed %q", outcome, category, tc.category)
			}
			// Given again, the same file is rejected for being a repeat, which says so.
			code, stderr = importFile(tc.format, tc.body)
			if code != ExitRejected {
				t.Fatalf("repeat: exit %d, want %d: %s", code, ExitRejected, stderr)
			}
			if want := "rejected: this exact file was given before and rejected"; !strings.Contains(stderr, want) {
				t.Errorf("repeat: stderr %q does not say %q", stderr, want)
			}
			if outcome, category := lastRun(); outcome != "failed" || category == nil || *category != rejectionRepeated {
				t.Errorf("repeat: run outcome %q, category %v, want failed %q", outcome, category, rejectionRepeated)
			}
		})
	}
}

// A rejected import prints its check name and row or fixed refusal reason on stderr only, never
// leaks a marker value from the file into stderr or logs, and keeps sync.run.error_category as
// check_failed.
func TestRejectedImportDiagnosticsAndRedaction(t *testing.T) {
	ctx := context.Background()
	super := testpg.Migrated(t, ledger.NormaliserRev)
	sink := telemetrytest.New(t)
	env := map[string]string{
		config.EnvSuperuserDatabaseURL: super,
		config.EnvOwnerDatabaseURL:     testpg.UserURL(t, super, store.RoleOwner),
		config.EnvDatabaseURL:          testpg.UserURL(t, super, store.RoleApp),
		config.EnvOwnerPassword:        "owner-password",
		config.EnvAppPassword:          "app-password",
		config.EnvOTLPEndpoint:         sink.URL(),
		config.EnvEnvironment:          "test",
	}
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	runCmd := func(stdin string, fn func(context.Context, Env) int) (int, string) {
		t.Helper()
		var stderr bytes.Buffer
		code := fn(ctx, Env{Cfg: cfg, Stdin: strings.NewReader(stdin), Stdout: io.Discard, Stderr: &stderr})
		return code, stderr.String()
	}
	for _, spec := range []AccountSpec{
		{Slug: "bank-joint", Type: "joint", Currency: "GBP", Name: "Made-up Joint"},
		{Slug: "pf-fid", Type: "platform", Provider: "fidelity", Currency: "GBP", Name: "Made-up Fidelity"},
		{Slug: "pf-ft", Type: "platform", Provider: "freetrade", Currency: "GBP", Name: "Made-up Freetrade"},
		{Slug: "pf-avi", Type: "platform", Provider: "aviva", Currency: "GBP", Name: "Made-up Aviva"},
	} {
		if code, stderr := runCmd("", func(ctx context.Context, e Env) int { return AccountAdd(ctx, e, spec) }); code != ExitOK {
			t.Fatalf("add %s exit %d: %s", spec.Slug, code, stderr)
		}
	}
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const marker = "CANARY-REJECT-MARKER-7b3e"
	cases := []struct {
		name       string
		slug       string
		format     string
		body       string
		wantDetail string
	}{
		{
			name:   "manual-csv broken running balance",
			slug:   "bank-joint",
			format: FormatManualCSV,
			body: strings.Join([]string{
				"date,type,amount,balance_after,description",
				"2030-02-01,PAY,10.00,10.00," + marker + "-row1",
				"2030-02-02,PAY,10.00,25.00," + marker + "-row2",
			}, "\n"),
			wantDetail: "running-balance check failed at row 2",
		},
		{
			name:   "fidelity transactions unknown type",
			slug:   "pf-fid",
			format: string(importer.FormatFidelityTransactionsCSV),
			body: "\xef\xbb\xbf" +
				"Account ,All made-up accounts\r\n" +
				"Timeframe,Made-up range\r\n" +
				"Transaction type,All\r\n" +
				"Investment name,All\r\n" +
				"Valuations,Made-up\r\n" +
				"\r\n" +
				"Order date,Completion date,Transaction type,Investments,Product Wrapper,Account Number,Source investment,Amount,Quantity,Price per unit,Reference Number,Status,\r\n" +
				"05 Mar 2030,07 Mar 2030," + marker + "-type," + marker + "-fund,SIPP - Pension Savings Account,ACC00001234,,100.00,0,,REF001,Completed,\r\n",
			wantDetail: "fidelity csv: unknown type at row 1",
		},
		{
			name:   "freetrade unknown account type",
			slug:   "pf-ft",
			format: string(importer.FormatFreetradeActivityCSV),
			body: strings.Join([]string{
				"Value Date,Type,Details,Currency,Direction,Value,Account Type",
				"02/01/2030,CASH_TRANSFER," + marker + "-details,GBP,CASH_IN,100.00," + marker + "-acct",
			}, "\n"),
			wantDetail: "freetrade csv: unknown account type at row 1",
		},
		{
			name:   "aviva capture broken value check",
			slug:   "pf-avi",
			format: string(importer.FormatAvivaCapture),
			body: `{
				"schema_version": 1,
				"captured_at": "2030-02-01T12:00:00Z",
				"as_of": "2030-02-01",
				"plan_ref": "` + marker + `-plan",
				"total_value": "100.00",
				"funds": [{"name": "` + marker + `-fund", "units": "10", "price": "10.00", "value": "90.00", "allocation_percent": "100"}],
				"contributions_complete": true,
				"contributions_total": "0.00",
				"contributions": [],
				"value_history": []
			}`,
			wantDetail: "aviva-value check failed at row 1",
		},
		{
			name:       "aviva annual pdf unreadable",
			slug:       "pf-avi",
			format:     string(importer.FormatAvivaAnnualPDF),
			body:       "%PDF-1.4\n" + marker + "\n",
			wantDetail: "pension pdf: unreadable pdf",
		},
	}

	seenLogs := 0
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr := runCmd(tc.body, func(ctx context.Context, e Env) int {
				return Import(ctx, e, tc.slug, tc.format, marker+"-file.dat")
			})
			if code != ExitRejected {
				t.Fatalf("exit %d, want %d: %s", code, ExitRejected, stderr)
			}
			if !strings.Contains(stderr, tc.wantDetail) {
				t.Errorf("stderr %q does not contain %q", stderr, tc.wantDetail)
			}
			if strings.Contains(stderr, marker) {
				t.Errorf("stderr leaks file marker %q: %s", marker, stderr)
			}

			var outcome, category string
			if err := st.DB().QueryRow(ctx, `SELECT outcome, error_category FROM sync.run WHERE kind = 'import' ORDER BY id DESC LIMIT 1`).
				Scan(&outcome, &category); err != nil {
				t.Fatal(err)
			}
			if outcome != "failed" || category != "check_failed" {
				t.Errorf("run outcome=%q error_category=%q, want failed check_failed", outcome, category)
			}

			logs := sink.Logs()
			newLogs := logs[seenLogs:]
			seenLogs = len(logs)
			if len(newLogs) == 0 {
				t.Fatal("expected skip log record in OTLP logs")
			}
			for _, rec := range newLogs {
				if strings.Contains(rec.Body, marker) || strings.Contains(rec.Body, tc.wantDetail) {
					t.Errorf("log body leaks marker or detail: %q", rec.Body)
				}
				for k, v := range rec.Attrs {
					if strings.Contains(v, marker) || strings.Contains(v, tc.wantDetail) {
						t.Errorf("log attr %s=%q leaks marker or detail", k, v)
					}
				}
			}
		})
	}
	for _, sp := range sink.Spans() {
		if strings.Contains(sp.Name, marker) || strings.Contains(sp.StatusMessage, marker) {
			t.Errorf("span leaks marker: %+v", sp)
		}
		for k, v := range sp.Attrs {
			if strings.Contains(v, marker) {
				t.Errorf("span attr %s=%q leaks marker", k, v)
			}
		}
	}
}
