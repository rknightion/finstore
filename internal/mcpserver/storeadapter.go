package mcpserver

import (
	"context"
	"time"

	"github.com/rknightion/finstore/internal/store"
)

// storeReader is the part of *store.Reader the adapter calls. The real reader satisfies it; a test
// puts a fake behind the adapter to reach errors the real one only gives after a 30 second wait.
type storeReader interface {
	Overview(ctx context.Context) (store.Overview, error)
	SearchTransactions(ctx context.Context, p store.SearchParams) ([]store.TransactionRow, bool, error)
	SpendingSummary(ctx context.Context, p store.SummaryParams) ([]store.SummaryGroup, bool, error)
	DescribeSchema(ctx context.Context, schema string) ([]store.Relation, error)
	Query(ctx context.Context, sql string, limits store.Limits) (store.Result, error)
	Portfolio(ctx context.Context, p store.PortfolioParams) ([]store.PortfolioAccount, bool, error)
	PensionSummary(ctx context.Context, p store.PensionSummaryParams) (store.PensionSummary, bool, error)
	RecurringPayments(ctx context.Context, p store.RecurringParams) (store.Recurring, bool, error)
	Payees(ctx context.Context, p store.PayeesParams) ([]store.PayeeRow, bool, error)
	CashFlow(ctx context.Context, p store.CashFlowParams) (store.CashFlow, bool, error)
	FinanceProfile(ctx context.Context, p store.FinanceProfileParams) (store.FinanceProfile, bool, error)
}

// FromStore returns the Reader the tools read through, backed by the store's MCP reader. It maps the
// store's row types onto the tools' output types (the MCP schema) and nothing else: the reader's
// errors pass through unchanged, because store.Outcome classifies them, and the reader enforces its
// own limits (the Limits in the params say what the tool asked for, and the byte caps are the
// store's).
func FromStore(r *store.Reader) Reader { return adapter{r} }

type adapter struct{ r storeReader }

func (a adapter) Overview(ctx context.Context) (Overview, error) {
	o, err := a.r.Overview(ctx)
	if err != nil {
		return Overview{}, err
	}
	out := Overview{Accounts: make([]Account, len(o.Accounts)), Sources: make([]SyncSource, len(o.Sources))}
	for i, acc := range o.Accounts {
		gaps := make([]Gap, len(acc.Gaps))
		for j, g := range acc.Gaps {
			gaps[j] = Gap{From: g.From, To: g.To, Reason: g.Reason, DiffMinor: g.DiffMinor}
		}
		out.Accounts[i] = Account{
			AccountSlug: acc.AccountSlug, Source: acc.Source, Feed: acc.Feed, Type: acc.Type, Name: acc.Name,
			Currency: acc.Currency, Closed: acc.Closed, EndedOn: acc.EndedOn, EarliestDate: acc.EarliestDate,
			LatestDate: acc.LatestDate, TransactionCount: acc.TransactionCount,
			ReconciliationState: acc.ReconciliationState, ReconciledThrough: acc.ReconciledThrough,
			LastDiffMinor: acc.LastDiffMinor, Gaps: gaps, LatestStatementDate: acc.LatestStatementDate,
			FailedOn: acc.FailedOn,
		}
	}
	for i, s := range o.Sources {
		var days *int64
		if s.DaysToExpiry != nil {
			d := int64(*s.DaysToExpiry)
			days = &d
		}
		var imports *map[string]*string
		if s.LastImportAt != nil {
			m := make(map[string]*string, len(s.LastImportAt))
			for slug, t := range s.LastImportAt {
				m[slug] = rfc3339(t)
			}
			imports = &m
		}
		out.Sources[i] = SyncSource{
			Source: s.Source, ConsentState: s.ConsentState, EndReason: s.EndReason, ApprovedAt: rfc3339(s.ApprovedAt),
			ExpectedExpiryAt: rfc3339(s.ExpectedExpiryAt), DaysToExpiry: days, LastSyncOKAt: rfc3339(s.LastSyncOKAt),
			LastRunOutcome: s.LastRunOutcome, LastRunErrorCategory: s.LastRunErrorCategory, LastImportAt: imports,
		}
	}
	return out, nil
}

func (a adapter) SearchTransactions(ctx context.Context, p SearchParams) ([]Transaction, bool, error) {
	rows, truncated, err := a.r.SearchTransactions(ctx, store.SearchParams{
		Accounts: p.Accounts, From: day(p.From), To: day(p.To), Text: p.Text, Category: p.Category,
		EffectiveCategory: p.EffectiveCategory, Direction: p.Direction, MinAmount: p.MinAmount, MaxAmount: p.MaxAmount,
		IncludeDetail: p.IncludeDetail, Limit: p.Limits.MaxRows,
	})
	if err != nil {
		return nil, false, err
	}
	out := make([]Transaction, len(rows))
	for i, r := range rows {
		out[i] = Transaction{
			ID: r.ID, AccountSlug: r.AccountSlug, TxnDate: r.TxnDate, CreatedAt: rfc3339(r.CreatedAt),
			AmountMinor: r.AmountMinor, Currency: r.Currency, Status: r.Status, Description: r.Description,
			Counterparty: r.Counterparty, MerchantName: r.MerchantName, Category: r.Category, Notes: r.Notes,
			PotSlug: r.PotSlug, Detail: r.Detail,
		}
	}
	return out, truncated, nil
}

func (a adapter) SpendingSummary(ctx context.Context, p SummaryParams) ([]SummaryGroup, bool, error) {
	exclude := p.ExcludePotTransfers
	rows, truncated, err := a.r.SpendingSummary(ctx, store.SummaryParams{
		GroupBy: p.GroupBy, From: p.From.Format(time.DateOnly), To: p.To.Format(time.DateOnly),
		Accounts: p.Accounts, Direction: p.Direction, ExcludePotTransfers: &exclude, FlowClasses: p.FlowClasses,
		IncludePending: p.IncludePending, Limit: p.Limits.MaxRows,
	})
	if err != nil {
		return nil, false, err
	}
	out := make([]SummaryGroup, len(rows))
	for i, g := range rows {
		out[i] = SummaryGroup{Key: g.Key, PayeeID: g.PayeeID, Currency: g.Currency, TotalMinor: g.TotalMinor, Count: g.Count}
	}
	return out, truncated, nil
}

func (a adapter) DescribeSchema(ctx context.Context, schema string) ([]Relation, error) {
	rels, err := a.r.DescribeSchema(ctx, schema)
	if err != nil {
		return nil, err
	}
	out := make([]Relation, len(rels))
	for i, rel := range rels {
		cols := make([]Column, len(rel.Columns))
		for j, c := range rel.Columns {
			cols[j] = Column{Name: c.Name, Type: c.Type, Nullable: c.Nullable}
		}
		var comment *string
		if rel.Comment != "" {
			c := rel.Comment
			comment = &c
		}
		out[i] = Relation{Schema: rel.Schema, Name: rel.Name, Kind: rel.Kind, Comment: comment, Columns: cols}
	}
	return out, nil
}

func (a adapter) Query(ctx context.Context, sql string, limits Limits) (Result, error) {
	res, err := a.r.Query(ctx, sql, store.Limits{MaxRows: limits.MaxRows, MaxBytes: limits.MaxBytes})
	if err != nil {
		return Result{}, err
	}
	return Result{Columns: res.Columns, Rows: res.Rows, Truncated: res.Truncated, Elapsed: res.Elapsed}, nil
}

func (a adapter) Portfolio(ctx context.Context, p PortfolioParams) ([]PortfolioAccount, bool, error) {
	rows, truncated, err := a.r.Portfolio(ctx, store.PortfolioParams{Accounts: p.Accounts, Limit: p.Limits.MaxRows})
	if err != nil {
		return nil, false, err
	}
	out := make([]PortfolioAccount, len(rows))
	for i, acc := range rows {
		holdings := make([]Holding, len(acc.Holdings))
		for j, h := range acc.Holdings {
			holdings[j] = Holding(h)
		}
		out[i] = PortfolioAccount{
			AccountSlug: acc.AccountSlug, Provider: acc.Provider, AsOf: acc.AsOf, TotalMinor: acc.TotalMinor,
			CashMinor: acc.CashMinor, Currency: acc.Currency, ReconciliationState: acc.ReconciliationState,
			Holdings: holdings,
		}
	}
	return out, truncated, nil
}

func (a adapter) PensionSummary(ctx context.Context, p PensionSummaryParams) (PensionSummaryData, bool, error) {
	s, truncated, err := a.r.PensionSummary(ctx, store.PensionSummaryParams{Accounts: p.Accounts,
		FromTaxYear: p.FromTaxYear, ToTaxYear: p.ToTaxYear, Limit: p.Limits.MaxRows})
	if err != nil {
		return PensionSummaryData{}, false, err
	}
	out := PensionSummaryData{
		TaxYears: make([]TaxYearFlows, len(s.TaxYears)), Returns: make([]InvestmentReturn, len(s.Returns)),
		StatementCharges: make([]StatementCharge, len(s.StatementCharges)), Missing: make([]MissingData, len(s.Missing)),
	}
	for i, v := range s.TaxYears {
		out.TaxYears[i] = TaxYearFlows(v)
	}
	for i, v := range s.Returns {
		out.Returns[i] = InvestmentReturn(v)
	}
	for i, v := range s.StatementCharges {
		out.StatementCharges[i] = StatementCharge(v)
	}
	for i, v := range s.Missing {
		out.Missing[i] = MissingData(v)
	}
	return out, truncated, nil
}

func (a adapter) RecurringPayments(ctx context.Context, p RecurringParams) (RecurringData, bool, error) {
	rec, truncated, err := a.r.RecurringPayments(ctx, store.RecurringParams{Statuses: p.Statuses,
		IncludeIgnored: p.IncludeIgnored, ChangedOnly: p.ChangedOnly, Query: p.Query, Sort: p.Sort, Limit: p.Limits.MaxRows})
	if err != nil {
		return RecurringData{}, false, err
	}
	out := RecurringData{Series: make([]RecurringSeries, len(rec.Series)), AnnualCostTotal: make([]AnnualCostTotal, len(rec.AnnualCostTotal))}
	for i, v := range rec.Series {
		changes := make([]PriceChange, len(v.PriceChanges))
		for j, c := range v.PriceChanges {
			changes[j] = PriceChange(c)
		}
		out.Series[i] = RecurringSeries{SeriesKey: v.SeriesKey, PayeeID: v.PayeeID, PayeeName: v.PayeeName,
			Evidence: v.Evidence, Cadence: v.Cadence, AmountKind: v.AmountKind, Occurrences: v.Occurrences,
			FirstDate: v.FirstDate, LastDate: v.LastDate, LastAmountMinor: v.LastAmountMinor,
			TypicalAmountMinor: v.TypicalAmountMinor, Currency: v.Currency, AnnualCostMinor: v.AnnualCostMinor,
			NextExpectedDate: v.NextExpectedDate, Status: v.Status, PriceChanges: changes, Change12mMinor: v.Change12mMinor,
			FlowClass: v.FlowClass, Category: v.Category, CategoryName: v.CategoryName, AccountSlugs: v.AccountSlugs,
			OperatorState: v.OperatorState, Confidence: v.Confidence}
	}
	for i, v := range rec.AnnualCostTotal {
		out.AnnualCostTotal[i] = AnnualCostTotal(v)
	}
	return out, truncated, nil
}

func (a adapter) Payees(ctx context.Context, p PayeesParams) ([]PayeeRow, bool, error) {
	rows, truncated, err := a.r.Payees(ctx, store.PayeesParams{Query: p.Query, FlowClass: p.FlowClass,
		From: day(p.From), To: day(p.To), Sort: p.Sort, Limit: p.Limits.MaxRows})
	if err != nil {
		return nil, false, err
	}
	out := make([]PayeeRow, len(rows))
	for i, v := range rows {
		years := make([]PayeeYear, len(v.Years))
		for j, y := range v.Years {
			years[j] = PayeeYear(y)
		}
		out[i] = PayeeRow{PayeeID: v.PayeeID, PayeeName: v.PayeeName, Currency: v.Currency, FlowClass: v.FlowClass,
			Category: v.Category, CategoryName: v.CategoryName, Employer: v.Employer, FirstDate: v.FirstDate,
			LastDate: v.LastDate, TxnCount: v.TxnCount, OutMinor: v.OutMinor, InMinor: v.InMinor, Keys: v.Keys,
			NameVariants: v.NameVariants, Years: years}
	}
	return out, truncated, nil
}

func (a adapter) CashFlow(ctx context.Context, p CashFlowParams) (CashFlowData, bool, error) {
	cf, truncated, err := a.r.CashFlow(ctx, store.CashFlowParams{FromMonth: p.FromMonth, ToMonth: p.ToMonth, Scopes: p.Scopes,
		CategoryLimit: p.CategoryLimit, IncludePending: p.IncludePending, Limit: p.Limits.MaxRows})
	if err != nil {
		return CashFlowData{}, false, err
	}
	out := CashFlowData{Months: make([]MonthFlow, len(cf.Months)), Categories: make([]CategoryMonth, len(cf.Categories)),
		Upcoming: make([]UpcomingPayment, len(cf.Upcoming))}
	for i, v := range cf.Months {
		out.Months[i] = MonthFlow(v)
	}
	for i, v := range cf.Categories {
		out.Categories[i] = CategoryMonth(v)
	}
	for i, v := range cf.Upcoming {
		out.Upcoming[i] = UpcomingPayment(v)
	}
	return out, truncated, nil
}

func (a adapter) FinanceProfile(ctx context.Context, p FinanceProfileParams) (FinanceProfileData, bool, error) {
	v, truncated, err := a.r.FinanceProfile(ctx, store.FinanceProfileParams{Limit: p.Limits.MaxRows})
	if err != nil {
		return FinanceProfileData{}, false, err
	}
	out := FinanceProfileData{Span: ProfileSpan(v.Span), SalaryDay: v.SalaryDay,
		Accounts: make([]ProfileAccount, len(v.Accounts)), MonthlyMedians: make([]ProfileMedian, len(v.MonthlyMedians)),
		Recurring: make([]ProfileRecurring, len(v.Recurring)), TopPayees: make([]ProfilePayee, len(v.TopPayees)),
		TopSeries: make([]ProfileSeries, len(v.TopSeries)), Anomalies90d: make([]ProfileAnomalyCount, len(v.Anomalies90d))}
	for i, x := range v.Accounts {
		out.Accounts[i] = ProfileAccount(x)
	}
	for i, x := range v.MonthlyMedians {
		out.MonthlyMedians[i] = ProfileMedian(x)
	}
	for i, x := range v.Recurring {
		out.Recurring[i] = ProfileRecurring(x)
	}
	for i, x := range v.TopPayees {
		out.TopPayees[i] = ProfilePayee(x)
	}
	for i, x := range v.TopSeries {
		out.TopSeries[i] = ProfileSeries(x)
	}
	for i, x := range v.Anomalies90d {
		out.Anomalies90d[i] = ProfileAnomalyCount(x)
	}
	tc := v.ToCorrect
	out.ToCorrect = ProfileToCorrect{UnnamedCategories: tc.UnnamedCategories,
		UnclassifiedSpending:    make([]ProfileUnclassified, len(tc.UnclassifiedSpending)),
		UnclassifiedOBTransfers: tc.UnclassifiedOBTransfers, UnpairedCardCredits: tc.UnpairedCardCredits,
		RuleProblems: tc.RuleProblems}
	for i, x := range tc.UnclassifiedSpending {
		out.ToCorrect.UnclassifiedSpending[i] = ProfileUnclassified(x)
	}
	return out, truncated, nil
}

// day formats an optional date the way the store takes it: YYYY-MM-DD, empty for none.
func day(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.DateOnly)
}

// rfc3339 formats an instant in UTC, nil for nil.
func rfc3339(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
