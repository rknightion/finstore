package app

import (
	"context"
	"testing"
	"time"

	"github.com/rknightion/finstore/internal/importer"
)

// An ended file-fed investment account whose export lacks a row can have its difference accepted.
// It is refused while the account is open, a different difference is a mismatch again, and a
// rebuild reproduces the record.
func TestAcceptDifferenceOnAnEndedInvestmentAccount(t *testing.T) {
	r := newInvestmentRig(t)
	investmentFormats[string(importer.FormatFreetradeActivityCSV)] = importer.FreetradeActivityNormaliser{}
	if code, out := r.add(AccountSpec{Slug: "ft", Type: "platform", Provider: "freetrade", Currency: "GBP", Name: "Made-up", ExpectsImports: true}); code != ExitOK {
		t.Fatalf("add: exit %d: %s", code, out)
	}
	load := func(rows ...string) {
		t.Helper()
		file := "Value Date,Type,Details,Currency,Direction,Value,Account Type"
		for _, row := range rows {
			file += "\n" + row + ",Self-Invested Personal Pension (SIPP)"
		}
		if code, out := r.run(file, func(ctx context.Context, e Env) int {
			return Import(ctx, e, "ft", string(importer.FormatFreetradeActivityCSV), "made-up.csv")
		}); code != ExitOK {
			t.Fatalf("import: exit %d: %s", code, out)
		}
	}
	end := func(last *time.Time) {
		t.Helper()
		if code, out := r.run("", func(ctx context.Context, e Env) int { return AccountEnd(ctx, e, "ft-sipp", last) }); code != ExitOK {
			t.Fatalf("end: exit %d: %s", code, out)
		}
	}
	accept := func(slug string) (int, string) {
		return r.run("", func(ctx context.Context, e Env) int {
			return AcceptDifference(ctx, e, slug, "the export lacks the paying rows")
		})
	}
	wantState := func(want string) {
		t.Helper()
		var got string
		if err := r.st.DB().QueryRow(context.Background(), "SELECT reconciliation_state FROM agent.coverage WHERE account_slug = 'ft-sipp'").Scan(&got); err != nil || got != want {
			t.Fatalf("coverage state %q, want %q: %v", got, want, err)
		}
	}
	// Money out with nothing that paid for it, so the closed account does not come to zero.
	load("07/01/2030,CASH_TRANSFER,\"100.00 GBP cash transfer\",GBP,CASH_OUT,-100.00")

	for _, slug := range []string{"ft-sipp", "ft"} {
		if code, out := accept(slug); code != ExitError {
			t.Fatalf("accept on %s before the end: exit %d: %s", slug, code, out)
		}
	}
	day := time.Date(2030, 1, 9, 0, 0, 0, 0, time.UTC)
	end(&day)
	wantState("mismatch")
	if code, out := accept("ft-sipp"); code != ExitOK {
		t.Fatalf("accept: exit %d: %s", code, out)
	}
	wantState("reconciled")

	// Clearing the end leaves nothing to check, and ending it again keeps the acceptance.
	end(nil)
	wantState("not_checked")
	end(&day)
	wantState("reconciled")

	load("08/01/2030,CASH_TRANSFER,\"40.00 GBP cash transfer\",GBP,CASH_IN,40.00")
	wantState("mismatch")

	if code, out := r.run("", func(ctx context.Context, e Env) int { return Renormalise(ctx, e, true) }); code != ExitOK {
		t.Fatalf("renormalise --verify: exit %d: %s", code, out)
	}
}
