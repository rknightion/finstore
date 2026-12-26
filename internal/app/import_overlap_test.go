package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rknightion/finstore/internal/config"
	"github.com/rknightion/finstore/internal/importer/importertest"
	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/testpg"
)

// Overlapping imports through the CLI (`account add`, `import`, `coverage`) must report mismatch
// rather than reconciled when cross-format statements or a hand-corrected CSV duplicate rows.
func TestImportOverlappingStatementsFailCoverageViaCLI(t *testing.T) {
	t.Parallel()
	pdf := func() string {
		g := importertest.New(40000, []importertest.Row{
			{Date: "03 Jan 30", Desc: "MADE UP PAYROLL", Type: "FPI", In: 12000},
			{Date: "20 Jan 30", Desc: "MADE UP SHOP", Type: "DEB", Out: 2000},
		})
		g.Start = time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)
		g.End = time.Date(2030, time.January, 31, 0, 0, 0, 0, time.UTC)
		g.SortCode, g.Account = "11-22-33", "12345678"
		return string(g.PDF())
	}()
	overlapCSV := "date,type,amount,balance_after,description\n" +
		"2030-01-20,DEB,-20.00,500.00,MADE UP SHOP\n" +
		"2030-02-05,DEB,-10.00,490.00,MADE UP COFFEE\n"
	origCSV := "date,type,amount,balance_after,description\n" +
		"2030-01-03,DEB,-5.00,95.00,MADE UP TYPO\n" +
		"2030-01-10,DEB,-10.00,85.00,MADE UP OTHER\n"
	fixedCSV := "date,type,amount,balance_after,description\n" +
		"2030-01-03,DEB,-5.00,95.00,MADE UP FIXED\n" +
		"2030-01-10,DEB,-10.00,85.00,MADE UP OTHER\n"
	origCycleCSV := "date,type,amount,balance_after,description\n" +
		"2030-01-05,FPI,30.00,130.00,MADE UP REFUND TYPO\n" +
		"2030-01-05,DEB,-30.00,100.00,MADE UP SHOP TYPO\n"
	fixedCycleCSV := "date,type,amount,balance_after,description\n" +
		"2030-01-05,FPI,30.00,130.00,MADE UP REFUND FIXED\n" +
		"2030-01-05,DEB,-30.00,100.00,MADE UP SHOP FIXED\n"

	type fileInput struct {
		format, name, body string
	}
	cases := []struct {
		name       string
		docs       []fileInput
		wantFailed string
		wantDiff   int64
	}{
		{
			name: "cross-format pdf then csv",
			docs: []fileInput{
				{FormatHalifaxPDF, "jan.pdf", pdf},
				{FormatManualCSV, "overlap.csv", overlapCSV},
			},
			wantFailed: "2030-01-20",
			wantDiff:   2000,
		},
		{
			name: "cross-format csv then pdf",
			docs: []fileInput{
				{FormatManualCSV, "overlap.csv", overlapCSV},
				{FormatHalifaxPDF, "jan.pdf", pdf},
			},
			wantFailed: "2030-01-20",
			wantDiff:   2000,
		},
		{
			name: "corrected csv original then fixed",
			docs: []fileInput{
				{FormatManualCSV, "orig.csv", origCSV},
				{FormatManualCSV, "fixed.csv", fixedCSV},
			},
			wantFailed: "2030-01-03",
			wantDiff:   500,
		},
		{
			name: "corrected csv fixed then original",
			docs: []fileInput{
				{FormatManualCSV, "fixed.csv", fixedCSV},
				{FormatManualCSV, "orig.csv", origCSV},
			},
			wantFailed: "2030-01-03",
			wantDiff:   500,
		},
		{
			name: "corrected csv balanced cycle original then fixed",
			docs: []fileInput{
				{FormatManualCSV, "orig-cycle.csv", origCycleCSV},
				{FormatManualCSV, "fixed-cycle.csv", fixedCycleCSV},
			},
			wantFailed: "2030-01-05",
			wantDiff:   0,
		},
		{
			name: "corrected csv balanced cycle fixed then original",
			docs: []fileInput{
				{FormatManualCSV, "fixed-cycle.csv", fixedCycleCSV},
				{FormatManualCSV, "orig-cycle.csv", origCycleCSV},
			},
			wantFailed: "2030-01-05",
			wantDiff:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			super := testpg.Migrated(t, ledger.NormaliserRev)
			envMap := map[string]string{
				config.EnvSuperuserDatabaseURL: super,
				config.EnvOwnerDatabaseURL:     testpg.UserURL(t, super, store.RoleOwner),
				config.EnvDatabaseURL:          testpg.UserURL(t, super, store.RoleApp),
				config.EnvOwnerPassword:        "owner-password",
				config.EnvAppPassword:          "app-password",
			}
			cfg, err := config.Load(func(k string) string { return envMap[k] })
			if err != nil {
				t.Fatal(err)
			}
			runCmd := func(stdin string, fn func(context.Context, Env) int) (int, string, string) {
				t.Helper()
				var stdout, stderr bytes.Buffer
				code := fn(ctx, Env{Cfg: cfg, Stdin: strings.NewReader(stdin), Stdout: &stdout, Stderr: &stderr})
				return code, stdout.String(), stderr.String()
			}
			if code, _, stderr := runCmd("", func(ctx context.Context, e Env) int {
				return AccountAdd(ctx, e, AccountSpec{Slug: "bank-joint", Type: "joint", Currency: "GBP", Name: "Made-up Joint"})
			}); code != ExitOK {
				t.Fatalf("account add exit %d: %s", code, stderr)
			}
			for _, d := range tc.docs {
				if code, _, stderr := runCmd(d.body, func(ctx context.Context, e Env) int {
					return Import(ctx, e, "bank-joint", d.format, d.name)
				}); code != ExitOK {
					t.Fatalf("import %s exit %d: %s", d.name, code, stderr)
				}
			}
			code, out, stderr := runCmd("", func(ctx context.Context, e Env) int { return Coverage(ctx, e, true) })
			if code != ExitOK {
				t.Fatalf("coverage exit %d: %s", code, stderr)
			}
			var rows []store.CoverageRow
			if err := json.Unmarshal([]byte(out), &rows); err != nil {
				t.Fatalf("decode coverage JSON: %v\n%s", err, out)
			}
			if len(rows) != 1 {
				t.Fatalf("got %d coverage rows, want 1", len(rows))
			}
			got := rows[0]
			if got.ReconciliationState != store.StateMismatch {
				t.Fatalf("coverage state %q, want %q", got.ReconciliationState, store.StateMismatch)
			}
			if got.FailedOn == nil || got.FailedOn.Format(time.DateOnly) != tc.wantFailed {
				t.Fatalf("failed_on = %v, want %s", got.FailedOn, tc.wantFailed)
			}
			if got.LastDiffMinor == nil || *got.LastDiffMinor != tc.wantDiff {
				t.Fatalf("last_diff_minor = %v, want %d", got.LastDiffMinor, tc.wantDiff)
			}
		})
	}
}
