package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/codes"

	"github.com/rknightion/finstore/internal/semconv"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/testpg"
)

// Testing 8: the tools against the store's real reader on a private cluster, bootstrapped and
// migrated as production is, with a few made-up rows in core.

var testNS = uuid.MustParse("1b7a6d3e-5a4f-4c52-9a0e-6f1f0d9b7c11")

// realCluster is a bootstrapped and migrated cluster with a small ledger.
type realCluster struct {
	super, mcp string
}

func newRealCluster(t *testing.T) realCluster {
	t.Helper()
	return newRealClusterAt(t, 1)
}

// newRealClusterAt is newRealCluster migrated to the given normaliser revision.
func newRealClusterAt(t *testing.T, rev int) realCluster {
	t.Helper()
	ctx := context.Background()
	super := testpg.Migrated(t, rev)
	app, err := store.Open(ctx, testpg.UserURL(t, super, store.RoleApp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	acc := store.Account{ID: uuid.NewSHA1(testNS, []byte("uk_retail")), Source: "test", SourceKey: "uk_retail", Slug: "uk_retail",
		Type: "current", Feed: "api", Currency: "GBP", Name: "made-up current"}
	str := func(s string) *string { return &s }
	day := func(d int) time.Time { return time.Date(2030, 3, d, 0, 0, 0, 0, time.UTC) }
	txns := []store.Transaction{
		{SourceKey: "t1", AmountMinor: -450, Currency: "GBP", TxnDate: day(1), Status: "settled", Description: "Coffee 50%_off", MerchantName: str("Beans"), Category: str("eating_out")},
		{SourceKey: "t2", AmountMinor: -1250, Currency: "GBP", TxnDate: day(2), Status: "settled", Description: "Groceries", MerchantName: str("Shop"), Category: str("groceries")},
		{SourceKey: "t3", AmountMinor: 100000, Currency: "GBP", TxnDate: day(3), Status: "settled", Description: "Pay", Counterparty: str("Employer")},
		{SourceKey: "t4", AmountMinor: 2000, Currency: "EUR", TxnDate: day(4), Status: "settled", Description: "Refund", MerchantName: str("Beans")},
		{SourceKey: "t5", AmountMinor: -999, Currency: "GBP", TxnDate: day(5), Status: "declined", Description: "Declined", MerchantName: str("Shop"), Category: str("groceries")},
	}
	err = app.WithWriterLock(ctx, store.HolderTest, func(ctx context.Context, tx pgx.Tx) error {
		core, err := store.NewCore(tx, store.SchemaCore)
		if err != nil {
			return err
		}
		if err := core.UpsertAccount(ctx, acc); err != nil {
			return err
		}
		for i, tt := range txns {
			tt.ID, tt.AccountID, tt.Source = uuid.NewSHA1(testNS, []byte(tt.SourceKey)), acc.ID, "test"
			at := tt.TxnDate.Add(12 * time.Hour)
			tt.CreatedAt = &at
			if _, err := core.ApplyTransaction(ctx, tt, json.RawMessage(fmt.Sprintf(`{"id":%q}`, tt.SourceKey)),
				[]byte{byte(i + 1)}, at, int64(i+1)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	now := time.Date(2030, 3, 5, 12, 0, 0, 0, time.UTC)
	cid, err := store.CreateConsent(ctx, app.DB(), "test", now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("consent: %v", err)
	}
	if err := store.SetCurrentConsent(ctx, app.DB(), cid); err != nil {
		t.Fatalf("current consent: %v", err)
	}
	expiry := now.Add(90 * 24 * time.Hour)
	if _, err := store.TransitionConsent(ctx, app.DB(), cid, store.ConsentTransition{
		To: store.ConsentActive, At: now.Add(-time.Hour), ExpectedExpiryAt: &expiry,
	}); err != nil {
		t.Fatalf("approve consent: %v", err)
	}
	reason := "access_denied"
	if _, err := store.TransitionConsent(ctx, app.DB(), cid, store.ConsentTransition{
		To: store.ConsentLost, At: now, Reason: &reason,
	}); err != nil {
		t.Fatalf("lose consent: %v", err)
	}
	rid, err := store.StartRun(ctx, app.DB(), "test", "sync", now.Add(-time.Minute))
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	cat := "consent_lost"
	if err := store.FinishRun(ctx, app.DB(), rid, store.RunResult{
		FinishedAt: now, Outcome: "failed", ErrorCategory: &cat,
	}); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	return realCluster{super: super, mcp: testpg.UserURL(t, super, store.RoleMCP)}
}

// realRig is a server over the real reader, opened as serve opens it: with telemetry and
// ForAgentSQL.
func newRealRig(t *testing.T, c realCluster) *rig {
	t.Helper()
	var reader *store.Reader
	r := newRigWith(t, func(r *rig) Reader {
		var err error
		reader, err = store.OpenReader(context.Background(), c.mcp,
			store.WithTelemetry(r.tp, r.mp), store.ForAgentSQL())
		if err != nil {
			t.Fatalf("OpenReader: %v", err)
		}
		t.Cleanup(reader.Close)
		if err := reader.CheckRole(context.Background()); err != nil {
			t.Fatal(err)
		}
		return FromStore(reader)
	}, nil)
	return r
}

func TestRealReaderAnswersEveryTool(t *testing.T) {
	r := newRealRig(t, newRealCluster(t))

	t.Run("overview", func(t *testing.T) {
		var out Overview
		decode(t, r.call(semconv.MCPToolOverview, map[string]any{}), &out)
		if len(out.Accounts) != 1 {
			t.Fatalf("accounts = %+v", out.Accounts)
		}
		a := out.Accounts[0]
		if a.AccountSlug != "uk_retail" || a.Source != "test" || a.Feed != "api" || a.Type != "current" || a.Currency != "GBP" ||
			a.TransactionCount != 5 || a.EarliestDate == nil || *a.EarliestDate != "2030-03-01" || a.LatestDate == nil || *a.LatestDate != "2030-03-05" ||
			a.Gaps == nil {
			t.Errorf("account = %+v", a)
		}
		if len(out.Sources) != 1 || out.Sources[0].Source != "test" ||
			out.Sources[0].EndReason == nil || *out.Sources[0].EndReason != "access_denied" ||
			out.Sources[0].LastRunErrorCategory == nil || *out.Sources[0].LastRunErrorCategory != "consent_lost" {
			t.Errorf("sources = %+v", out.Sources)
		}
	})
	t.Run("search", func(t *testing.T) {
		var out SearchOutput
		decode(t, r.call(semconv.MCPToolSearchTransactions, map[string]any{"accounts": []string{"uk_retail"}, "text": "50%_OFF"}), &out)
		if len(out.Transactions) != 1 || out.Transactions[0].Description != "Coffee 50%_off" || out.Transactions[0].AmountMinor != -450 ||
			out.Transactions[0].TxnDate != "2030-03-01" || out.Transactions[0].CreatedAt == nil || out.Transactions[0].Detail != nil {
			t.Errorf("search = %+v", out)
		}
		// % and _ match themselves: neither is a wildcard.
		decode(t, r.call(semconv.MCPToolSearchTransactions, map[string]any{"text": "50_%off"}), &out)
		if len(out.Transactions) != 0 {
			t.Errorf("a wildcard matched: %+v", out.Transactions)
		}
		decode(t, r.call(semconv.MCPToolSearchTransactions, map[string]any{"direction": "in", "from": "2030-03-03", "to": "2030-03-04", "include_detail": true}), &out)
		if len(out.Transactions) != 2 || out.Transactions[0].Detail == nil {
			t.Errorf("search in = %+v", out.Transactions)
		}
		decode(t, r.call(semconv.MCPToolSearchTransactions, map[string]any{"limit": 2}), &out)
		if len(out.Transactions) != 2 || !out.Truncated {
			t.Errorf("limit 2: %d rows truncated %v", len(out.Transactions), out.Truncated)
		}
	})
	t.Run("summary", func(t *testing.T) {
		var out SummaryOutput
		decode(t, r.call(semconv.MCPToolSpendingSummary, map[string]any{"from": "2030-03-01", "to": "2030-03-31", "group_by": "merchant"}), &out)
		// Out, declined left out: Shop 1250, Beans 450.
		if len(out.Groups) != 2 || out.Groups[0] != (SummaryGroup{Key: "Shop", Currency: "GBP", TotalMinor: 1250, Count: 1}) ||
			out.Groups[1] != (SummaryGroup{Key: "Beans", Currency: "GBP", TotalMinor: 450, Count: 1}) {
			t.Errorf("summary = %+v", out.Groups)
		}
		decode(t, r.call(semconv.MCPToolSpendingSummary, map[string]any{"from": "2030-03-01", "to": "2030-03-31", "group_by": "month", "direction": "in"}), &out)
		if len(out.Groups) != 2 || out.Groups[0].Key != "2030-03" || out.Groups[0].Currency != "EUR" && out.Groups[1].Currency != "EUR" {
			t.Errorf("summary in by month = %+v (one row per currency, never summed)", out.Groups)
		}
	})
	t.Run("describe", func(t *testing.T) {
		var out DescribeOutput
		decode(t, r.call(semconv.MCPToolDescribeSchema, map[string]any{"schema": "agent"}), &out)
		var found bool
		for _, rel := range out.Relations {
			if rel.Schema != "agent" {
				t.Errorf("relation of schema %q in an agent listing", rel.Schema)
			}
			if rel.Name == "transactions" {
				found = rel.Kind == "view" && rel.Comment != nil && len(rel.Columns) > 5
			}
		}
		if !found {
			t.Errorf("agent.transactions not described as a commented view: %+v", out.Relations)
		}
		decode(t, r.call(semconv.MCPToolDescribeSchema, map[string]any{}), &out)
		for _, rel := range out.Relations {
			if rel.Schema == "secret" {
				t.Errorf("the reader describes %s.%s", rel.Schema, rel.Name)
			}
		}
	})
	t.Run("query", func(t *testing.T) {
		var out QueryOutput
		decode(t, r.call(semconv.MCPToolQuerySQL, map[string]any{"sql": "SELECT count(*)::int AS n, 'x'::text AS s FROM agent.transactions"}), &out)
		if strings.Join(out.Columns, ",") != "n,s" || len(out.Rows) != 1 || fmt.Sprint(out.Rows[0]) != "[5 x]" {
			t.Errorf("query = %+v", out)
		}
		decode(t, r.call(semconv.MCPToolQuerySQL, map[string]any{"sql": "SELECT generate_series(1, 10)", "max_rows": 3}), &out)
		if len(out.Rows) != 3 || !out.Truncated {
			t.Errorf("max_rows 3: %d rows truncated %v", len(out.Rows), out.Truncated)
		}
	})

	t.Run("summary reads the flow classes", func(t *testing.T) {
		var out SummaryOutput
		base := map[string]any{"from": "2030-03-01", "to": "2030-03-31", "group_by": "payee"}
		with := func(extra map[string]any) map[string]any {
			m := map[string]any{}
			for k, v := range base {
				m[k] = v
			}
			for k, v := range extra {
				m[k] = v
			}
			return m
		}
		decode(t, r.call(semconv.MCPToolSpendingSummary, base), &out)
		if len(out.Groups) != 2 || out.Groups[0].Key != "Shop" || out.Groups[0].TotalMinor != 1250 || out.Groups[1].Key != "Beans" || out.Groups[1].TotalMinor != 450 {
			t.Errorf("payee summary = %+v", out.Groups)
		}
		decode(t, r.call(semconv.MCPToolSpendingSummary, with(map[string]any{"direction": "in"})), &out)
		if len(out.Groups) != 2 {
			t.Errorf("payee summary in = %+v", out.Groups)
		}
		// A class nothing has: nothing counts. Pending rows and pot transfers change nothing here.
		decode(t, r.call(semconv.MCPToolSpendingSummary, with(map[string]any{"flow_classes": []string{"investment"}, "include_pending": true, "exclude_pot_transfers": false})), &out)
		if len(out.Groups) != 0 || out.Groups == nil {
			t.Errorf("investment summary = %+v, want an empty list", out.Groups)
		}
		decode(t, r.call(semconv.MCPToolSpendingSummary, with(map[string]any{"group_by": "category"})), &out)
		if len(out.Groups) != 2 || out.Groups[0].Key != "groceries" || out.Groups[1].Key != "eating_out" {
			t.Errorf("category summary = %+v", out.Groups)
		}
	})
	t.Run("recurring_payments", func(t *testing.T) {
		var out RecurringPaymentsOutput
		decode(t, r.call(semconv.MCPToolRecurringPayments, map[string]any{}), &out)
		if out.Series == nil || out.AnnualCostTotal == nil || len(out.Series) != 0 || out.Truncated {
			t.Errorf("recurring = %+v, want empty lists", out)
		}
	})
	t.Run("payees", func(t *testing.T) {
		var out PayeesOutput
		decode(t, r.call(semconv.MCPToolPayees, map[string]any{}), &out)
		if len(out.Payees) < 3 || out.Truncated || out.Payees[0].PayeeName != "Shop" || out.Payees[0].OutMinor != 1250 ||
			out.Payees[0].Currency != "GBP" || len(out.Payees[0].Years) != 1 || out.Payees[0].Years[0].Year != 2030 {
			t.Errorf("payees = %+v", out)
		}
		decode(t, r.call(semconv.MCPToolPayees, map[string]any{"query": "BEANS", "from": "2030-03-01", "to": "2030-03-01"}), &out)
		if len(out.Payees) != 1 || out.Payees[0].PayeeName != "Beans" || out.Payees[0].OutMinor != 450 || out.Payees[0].TxnCount != 1 {
			t.Errorf("payees in a range = %+v", out)
		}
		decode(t, r.call(semconv.MCPToolPayees, map[string]any{"limit": 1}), &out)
		if len(out.Payees) != 1 || !out.Truncated {
			t.Errorf("payees limit 1 = %+v", out)
		}
	})
	t.Run("cash_flow", func(t *testing.T) {
		var out CashFlowOutput
		// The fixture is dated 2030: the default range (the last 12 complete months) holds none of it.
		decode(t, r.call(semconv.MCPToolCashFlow, map[string]any{}), &out)
		if len(out.Months) != 0 || out.Months == nil || out.Categories == nil || out.Upcoming == nil {
			t.Errorf("default range = %+v", out)
		}
		decode(t, r.call(semconv.MCPToolCashFlow, map[string]any{"from_month": "2030-03", "to_month": "2030-03", "scopes": []string{"personal"}, "category_limit": 1}), &out)
		if len(out.Months) != 2 || out.Months[0].Currency != "EUR" || out.Months[0].IncomeMinor != 2000 || out.Months[1].Currency != "GBP" ||
			out.Months[1].IncomeMinor != 100000 || out.Months[1].SpendingMinor != 1700 || out.Months[1].NetMinor != 98300 ||
			len(out.Categories) != 1 || out.Categories[0].SpendingMinor != 1250 || out.Truncated {
			t.Errorf("cash flow = %+v", out)
		}
	})
	t.Run("finance_profile", func(t *testing.T) {
		var out FinanceProfileOutput
		decode(t, r.call(semconv.MCPToolFinanceProfile, map[string]any{}), &out)
		if out.Span.FirstDate == nil || *out.Span.FirstDate != "2030-03-01" || *out.Span.LastDate != "2030-03-04" || len(out.Accounts) != 1 ||
			out.Accounts[0].Slug != "uk_retail" || out.Accounts[0].Scope != "personal" || out.Accounts[0].ScopeSource != "default" ||
			out.SalaryDay != nil || len(out.ToCorrect.UnclassifiedSpending) != 1 || out.ToCorrect.UnclassifiedSpending[0].Count != 2 ||
			out.ToCorrect.UnclassifiedSpending[0].AmountMinor != 1700 || out.Truncated {
			t.Errorf("finance profile = %+v", out)
		}
	})

	// Every call above was observed, none as anything but ok.
	for k := range r.counts() {
		if !strings.Contains(k, "/ok/") {
			t.Errorf("series %s", k)
		}
	}
}

func TestRealReaderSearchEffectiveCategory(t *testing.T) {
	c := newRealCluster(t)
	ctx := context.Background()
	owner, err := pgx.Connect(ctx, testpg.UserURL(t, c.super, store.RoleOwner))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close(ctx) })
	if _, err := owner.Exec(ctx, `INSERT INTO core.payee_setting (payee_key, category, entry_seq, entered_at)
		VALUES ('n:groceries', 'household', 1, now())`); err != nil {
		t.Fatal(err)
	}
	r := newRealRig(t, c)
	search := func(filter, value string) []Transaction {
		t.Helper()
		res := r.call(semconv.MCPToolSearchTransactions, map[string]any{filter: value})
		if res.IsError {
			t.Fatalf("search rejected %s: %s", filter, resultText(res))
		}
		var out SearchOutput
		decode(t, res, &out)
		return out.Transactions
	}
	if got := search("category", "household"); len(got) != 0 {
		t.Errorf("transaction category matched a payee setting: %+v", got)
	}
	if got := search("effective_category", "household"); len(got) != 1 || got[0].Description != "Groceries" ||
		got[0].Category == nil || *got[0].Category != "groceries" {
		t.Errorf("payee category search = %+v, want Groceries with its own category unchanged", got)
	}
	if got := search("effective_category", "(none)"); len(got) != 2 || got[0].Description != "Refund" || got[1].Description != "Pay" {
		t.Errorf("uncategorised search = %+v, want Refund and Pay", got)
	}
	if got := search("effective_category", "groceries"); len(got) != 1 || got[0].Status != "declined" {
		t.Errorf("declined category search = %+v, want the declined transaction only", got)
	}
}

// An account slug as the store takes it, an underscore and capitals included, passes the tools'
// own check and reaches the store.
func TestRealReaderAcceptsTheStoresSlugs(t *testing.T) {
	r := newRealRig(t, newRealCluster(t))
	var out SearchOutput
	for _, slug := range []string{"uk_retail", "UK_Retail", "a.b-c_1", "no-such-account"} {
		res := r.call(semconv.MCPToolSearchTransactions, map[string]any{"accounts": []string{slug}})
		if res.IsError {
			t.Errorf("slug %q refused: %s", slug, resultText(res))
		}
	}
	decode(t, r.call(semconv.MCPToolSearchTransactions, map[string]any{"accounts": []string{"uk_retail"}}), &out)
	if len(out.Transactions) != 5 {
		t.Errorf("uk_retail has %d transactions, want 5", len(out.Transactions))
	}
}

// Input the tools' own checks let through but the store refuses (a 101 character slug) is invalid,
// through the store's classification: the tool says why in one line, the outcome is invalid, and
// the span, the counter and the log agree.
func TestRealReaderInputRefusedByTheStoreIsInvalid(t *testing.T) {
	r := newRealRig(t, newRealCluster(t))
	res := r.call(semconv.MCPToolSearchTransactions, map[string]any{"accounts": []string{strings.Repeat("a", 101)}})
	if !res.IsError || strings.Contains(resultText(res), "store:") || strings.Contains(resultText(res), "\n") || resultText(res) == "" {
		t.Fatalf("result = %v %q, want a one-line error without the store's prefix", res.IsError, resultText(res))
	}
	span, _ := r.onlyCall(semconv.MCPToolSearchTransactions, semconv.MCPOutcomeInvalid, semconv.MCPClientUnknown)
	if span.Status.Code != codes.Error || span.Status.Description != semconv.MCPOutcomeInvalid {
		t.Errorf("span status %+v", span.Status)
	}
}

// Postgres, not Go, refuses what the role may not do, and the outcome is refused: a read of
// secret, a write, a second statement. The text for query_sql is Postgres's own, on one line.
func TestRealReaderRefusals(t *testing.T) {
	r := newRealRig(t, newRealCluster(t))
	for name, sql := range map[string]string{
		"secret":           "SELECT * FROM secret.oauth_token",
		"a write":          "INSERT INTO raw.fetch DEFAULT VALUES",
		"a second command": "SELECT 1; SELECT 2",
		"syntax":           "SELEC 1",
	} {
		res := r.call(semconv.MCPToolQuerySQL, map[string]any{"sql": sql})
		if !res.IsError || !strings.Contains(resultText(res), "SQLSTATE") || strings.Contains(resultText(res), "\n") {
			t.Errorf("%s: result = %v %q", name, res.IsError, resultText(res))
		}
	}
	counts := r.counts()
	if counts["query_sql/refused/"+semconv.MCPClientUnknown] != 4 || len(counts) != 1 {
		t.Errorf("counter = %v, want four refused", counts)
	}
}

// AC5 on the real path: a query_sql call's database span is named mcp.query and carries no
// statement, and the statement is nowhere in any span of the call.
func TestRealReaderQuerySpanHasNoSQL(t *testing.T) {
	r := newRealRig(t, newRealCluster(t))
	const canary = "CANARY_SQL_TEXT"
	r.call(semconv.MCPToolQuerySQL, map[string]any{"sql": "SELECT/**/'" + canary + "'::text"})
	r.call(semconv.MCPToolQuerySQL, map[string]any{"sql": "SELECT/**/'" + canary + "'::int"})
	var queries int
	for _, s := range r.spans() {
		if s.Name == "mcp.query" {
			queries++
		}
		// Name and attributes: what the exporter keeps. A failed statement's status text and events
		// quote the error here, before the exporter's allow-list replaces them (the end to end test
		// in package app reads the exported spans).
		if strings.Contains(strings.ToUpper(fmt.Sprint(s.Name, s.Attributes)), canary) {
			t.Errorf("span %q carries the statement: %v", s.Name, s.Attributes)
		}
		for _, kv := range s.Attributes {
			if kv.Key == semconv.SpanDBQueryText {
				t.Errorf("span %q carries db.query.text", s.Name)
			}
		}
	}
	if queries < 2 {
		t.Errorf("%d mcp.query spans, want one per statement at least", queries)
	}
}

// A statement past the role's 15 second statement_timeout is a timeout, not an error. This test
// waits the full 15 seconds: the timeout is the role's own, and the reader has no hook outside its
// package to shorten it.
func TestRealReaderStatementTimeoutIsATimeout(t *testing.T) {
	r := newRealRig(t, newRealCluster(t))
	start := time.Now()
	res := r.call(semconv.MCPToolQuerySQL, map[string]any{"sql": "SELECT pg_sleep(60)"})
	if took := time.Since(start); !res.IsError || took < 10*time.Second || took > 40*time.Second {
		t.Fatalf("result %v after %v, want an error near the 15 s statement timeout", res.IsError, took)
	}
	r.onlyCall(semconv.MCPToolQuerySQL, semconv.MCPOutcomeTimeout, semconv.MCPClientUnknown)
}

// The insight tools refuse invalid input as invalid, in one line, whichever layer notices (the
// store's own checks are tested in package store).
func TestRealReaderInsightToolsRefuseInvalidInput(t *testing.T) {
	r := newRealRig(t, newRealCluster(t))
	for tool, args := range map[string]map[string]any{
		semconv.MCPToolRecurringPayments: {"status": []string{"gone"}},
		semconv.MCPToolPayees:            {"sort": "alphabet"},
		semconv.MCPToolCashFlow:          {"from_month": "2030-13"},
		semconv.MCPToolSpendingSummary:   {"from": "2030-01-01", "to": "2030-01-02", "group_by": "payee", "flow_classes": []string{"pocket"}},
	} {
		res := r.call(tool, args)
		if !res.IsError || strings.Contains(resultText(res), "\n") || resultText(res) == "" {
			t.Errorf("%s: result = %v %q, want a one-line error", tool, res.IsError, resultText(res))
		}
	}
	if counts := r.counts(); counts["recurring_payments/invalid/"+semconv.MCPClientUnknown] != 1 ||
		counts["payees/invalid/"+semconv.MCPClientUnknown] != 1 || counts["cash_flow/invalid/"+semconv.MCPClientUnknown] != 1 ||
		counts["spending_summary/invalid/"+semconv.MCPClientUnknown] != 1 {
		t.Errorf("counter = %v", counts)
	}
}

// pension_summary reports income and corporate_action totals by tax year over the real store reader,
// and agent.investment_events returns ISINs from instrument provider keys.
func TestRealReaderFreetradeISINAndPensionSummary(t *testing.T) {
	ctx := context.Background()
	super := testpg.Migrated(t, 1)
	app, err := store.Open(ctx, testpg.UserURL(t, super, store.RoleApp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	platformID := uuid.NewSHA1(testNS, []byte("ft"))
	childID := uuid.NewSHA1(testNS, []byte("ft-sipp"))
	instID := uuid.NewSHA1(testNS, []byte("US0000000001"))
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	now := day(2031, time.January, 15).Add(12 * time.Hour)
	str := func(s string) *string { return &s }

	err = app.WithWriterLock(ctx, store.HolderTest, func(ctx context.Context, tx pgx.Tx) error {
		core, err := store.NewCore(tx, store.SchemaCore)
		if err != nil {
			return err
		}
		if err := core.UpsertAccount(ctx, store.Account{
			ID: platformID, Source: "investment:freetrade", SourceKey: "ft", Slug: "ft",
			Type: "platform", Feed: "file", Currency: "GBP", Name: "Freetrade", ExpectsImports: true,
		}); err != nil {
			return err
		}
		if err := core.UpsertAccount(ctx, store.Account{
			ID: childID, Source: "investment:freetrade", SourceKey: "sipp", Slug: "ft-sipp",
			Type: "pension", Feed: "file", Currency: "GBP", Name: "Freetrade SIPP", ParentID: &platformID, ExpectsImports: true,
		}); err != nil {
			return err
		}
		if err := core.EnsureReconciliation(ctx, childID, "closing_cash"); err != nil {
			return err
		}
		if err := core.EnsureInstrument(ctx, store.Instrument{
			ID: instID, Provider: "freetrade", ProviderKey: "US0000000001",
		}); err != nil {
			return err
		}
		events := []store.InvestmentEvent{
			{
				ID: uuid.NewSHA1(testNS, []byte("e1")), AccountID: childID, Source: "investment:freetrade", SourceKey: "k1",
				EventType: "buy", ProviderType: "BUY", InstrumentID: &instID, InstrumentName: str("Example Corp (US0000000001)"),
				OrderDate: day(2030, time.July, 1), SettleDate: new(day(2030, time.July, 3)), Units: str("10"),
				GrossMinor: -1000, CashMinor: -1000, FlowMinor: 0, Currency: "GBP",
			},
			{
				ID: uuid.NewSHA1(testNS, []byte("e2")), AccountID: childID, Source: "investment:freetrade", SourceKey: "k2",
				EventType: "income", ProviderType: "INVESTMENT_INCOME",
				OrderDate: day(2030, time.September, 1), GrossMinor: 290, CashMinor: 290, FlowMinor: 0, Currency: "GBP",
			},
			{
				ID: uuid.NewSHA1(testNS, []byte("e3")), AccountID: childID, Source: "investment:freetrade", SourceKey: "k3",
				EventType: "corporate_action", ProviderType: "CORPORATE_ACTION",
				OrderDate: day(2030, time.October, 1), GrossMinor: 1234, CashMinor: 1234, FlowMinor: 0, Currency: "GBP",
			},
		}
		for i, ev := range events {
			if _, err := core.ApplyInvestmentEvent(ctx, ev, json.RawMessage(fmt.Sprintf(`{"k":%q}`, ev.SourceKey)),
				[]byte{byte(i + 1)}, now, int64(i+1)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}

	r := newRealRig(t, realCluster{super: super, mcp: testpg.UserURL(t, super, store.RoleMCP)})
	var q QueryOutput
	decode(t, r.call(semconv.MCPToolQuerySQL, map[string]any{
		"sql": "SELECT isin FROM agent.investment_events WHERE account_slug = 'ft-sipp' AND event_type = 'buy'",
	}), &q)
	if len(q.Rows) != 1 || fmt.Sprint(q.Rows[0]) != "[US0000000001]" {
		t.Errorf("investment_events isin = %+v", q.Rows)
	}

	var ps PensionSummaryOutput
	decode(t, r.call(semconv.MCPToolPensionSummary, map[string]any{"accounts": []string{"ft"}}), &ps)
	if len(ps.TaxYears) != 1 || ps.TaxYears[0].TaxYear != "2030-31" ||
		ps.TaxYears[0].IncomeMinor != 290 || ps.TaxYears[0].CorporateActionsMinor != 1234 {
		t.Errorf("pension_summary tax_years = %+v", ps.TaxYears)
	}
}
