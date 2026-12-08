package telemetry

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otelmetric "go.opentelemetry.io/otel/metric"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/rknightion/finstore/internal/config"
	"github.com/rknightion/finstore/internal/semconv"
	"github.com/rknightion/finstore/internal/telemetry/telemetrytest"
)

// Synthetic canary fixtures covering OAuth secrets and financial PII. Every value is made up and
// non-hex (or checked outside trace/span IDs) so it cannot collide with generated trace IDs.
const (
	sabotageOAuthCode     = "CANARY-OAUTH-CODE-7c2x"
	sabotageOAuthEncoded  = "CANARY-OAUTH-CODE-7c2x/+=1"
	sabotageOAuthState    = "CANARY-OAUTH-STATE-91ay"
	sabotageAccessToken   = "CANARY-ACCESS-TOKEN-3m8v"
	sabotageRefreshToken  = "CANARY-REFRESH-TOKEN-6p4w"
	sabotageClientSecret  = "CANARY-CLIENT-SECRET-5r9n"
	sabotageBearer        = "CANARY-BEARER-2k7t"
	sabotageCookie        = "CANARY-COOKIE-8q3z"
	sabotageReferer       = "CANARY-REFERER-4w6y"
	sabotageEmail         = "canary-user-8e3z@example.invalid"
	sabotageAccountNumber = "84920173"
	sabotageSortCode      = "10-20-30"
	sabotageIBAN          = "GB00TEST10203084920173"
	sabotageBalance       = "98765.43"
	sabotageBalanceMinor  = int64(9876543)
	sabotageDescription   = "SYNTHETIC-TXN-DESC-9x7q"
	sabotagePayee         = "SYNTHETIC-PAYEE-CORP-4k2m"
	sabotageAccountID     = "acc-canary-9x4k"
)

func allPrivacyCanaries() []string {
	return []string{
		sabotageOAuthCode,
		sabotageOAuthEncoded,
		sabotageOAuthState,
		sabotageAccessToken,
		sabotageRefreshToken,
		sabotageClientSecret,
		sabotageBearer,
		sabotageCookie,
		sabotageReferer,
		sabotageEmail,
		sabotageAccountNumber,
		sabotageSortCode,
		sabotageIBAN,
		sabotageBalance,
		"9876543",
		sabotageDescription,
		sabotagePayee,
		sabotageAccountID,
	}
}

func assertCaught(t *testing.T, findings []telemetrytest.CanaryFinding, wantSurface, wantNeedle string) {
	t.Helper()
	for _, f := range findings {
		if f.Surface == wantSurface && (wantNeedle == "" || strings.Contains(f.Detail, wantNeedle)) {
			return
		}
	}
	t.Fatalf("seeded fault not caught: want surface %q mentioning %q, got findings %v", wantSurface, wantNeedle, findings)
}

func rawHTTPFixture(t *testing.T) (*Providers, *tracetest.InMemoryExporter) {
	t.Helper()
	mem := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(mem))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()); _ = mp.Shutdown(context.Background()) })
	return &Providers{Meter: mp.Meter("test"), MeterProvider: mp, TracerProvider: tp, LogHandler: slog.DiscardHandler}, mem
}

// Self-sabotage gate for HTTP/OAuth spans: injects deliberate OAuth query-param, header, status,
// event and link leaks (including the otelhttp 0.73.0 url.query regression from #244) and proves
// both that the production filter strips filter-covered faults and that checkHTTPHandlerSpans
// catches every fault that reaches the inspected spans.
func TestPrivacyCanarySelfSabotageOAuthSpanLeaks(t *testing.T) {
	canaries := allPrivacyCanaries()

	serveWithSabotage := func(t *testing.T, p *Providers, path string, inject func(r *http.Request, s trace.Span)) {
		t.Helper()
		mux := serveMux()
		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mux.ServeHTTP(w, r)
			if inject != nil {
				inject(r, trace.SpanFromContext(r.Context()))
			}
		})
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Auth-Request-Email", sabotageEmail)
		req.Header.Set("Authorization", "Bearer "+sabotageBearer)
		req.Header.Set("Cookie", "session="+sabotageCookie)
		req.Header.Set("Referer", "https://auth.example.test/?code="+sabotageReferer)
		HTTPHandler(wrapped, p).ServeHTTP(httptest.NewRecorder(), req)
	}

	callbackPath := "/callback/monzo?code=" + url.QueryEscape(sabotageOAuthEncoded) + "&state=" + sabotageOAuthState

	// Control: clean request passes through both raw and filtered pipelines with zero findings.
	t.Run("clean control passes", func(t *testing.T) {
		p, mem, _ := httpFixture(t)
		serveWithSabotage(t, p, callbackPath, nil)
		telemetrytest.AssertNoCanaryLeaks(t, checkHTTPHandlerSpans(mem.GetSpans(), canaries))
	})

	// Seeded faults injected into the server span before the exporter allow-list (simulating an
	// upstream otelhttp upgrade like #244 or a weakened exporter filter).
	rawFaults := []struct {
		name        string
		inject      func(r *http.Request, s trace.Span)
		wantSurface string
		wantNeedle  string
		stripped    bool // true when newFilteringExporter must drop this fault on the filtered path
	}{
		{
			name: "otelhttp 0.73.0 url.query leaking oauth code and state",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.String("url.query", r.URL.RawQuery))
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageOAuthEncoded,
			stripped:    true,
		},
		{
			name: "otelhttp url.query disallowed key",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.String("url.query", "code="+sabotageOAuthCode+"&state="+sabotageOAuthState))
			},
			wantSurface: "span.attr_disallowed",
			wantNeedle:  "url.query",
			stripped:    true,
		},
		{
			name: "url.full carrying oauth query params",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.String(semconv.SpanURLFull, "https://finstore.example.test"+r.URL.RequestURI()))
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageOAuthState,
			stripped:    true,
		},
		{
			name: "url.path carrying oauth code",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.String(semconv.SpanURLPath, "/callback/monzo?code="+sabotageOAuthCode))
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageOAuthCode,
			stripped:    false,
		},
		{
			name: "http.route carrying oauth state",
			inject: func(r *http.Request, _ trace.Span) {
				r.Pattern = "GET /callback/monzo?state=" + sabotageOAuthState
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageOAuthState,
			stripped:    false,
		},
		{
			name: "span name carrying oauth query string",
			inject: func(r *http.Request, _ trace.Span) {
				r.Pattern = "GET /callback/monzo?code=" + sabotageOAuthCode + "&state=" + sabotageOAuthState
			},
			wantSurface: "span.name",
			wantNeedle:  sabotageOAuthCode,
			stripped:    false,
		},
		{
			name: "authorization bearer header as string slice",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.StringSlice("http.request.header.authorization", r.Header.Values("Authorization")))
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageBearer,
			stripped:    true,
		},
		{
			name: "cookie header as string slice",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.StringSlice("http.request.header.cookie", r.Header.Values("Cookie")))
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageCookie,
			stripped:    true,
		},
		{
			name: "referer header carrying oauth code",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.StringSlice("http.request.header.referer", r.Header.Values("Referer")))
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageReferer,
			stripped:    true,
		},
		{
			name: "signed-in email header as string slice",
			inject: func(r *http.Request, s trace.Span) {
				s.SetAttributes(attribute.StringSlice("http.request.header.x-auth-request-email", r.Header.Values("X-Auth-Request-Email")))
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageEmail,
			stripped:    true,
		},
		{
			name: "span status quoting oauth client secret",
			inject: func(_ *http.Request, s trace.Span) {
				s.SetStatus(codes.Error, "token exchange failed for "+sabotageClientSecret)
			},
			wantSurface: "span.status",
			wantNeedle:  sabotageClientSecret,
			stripped:    true,
		},
		{
			name: "span event quoting access and refresh tokens",
			inject: func(_ *http.Request, s trace.Span) {
				s.RecordError(errors.New("access=" + sabotageAccessToken + " refresh=" + sabotageRefreshToken))
			},
			wantSurface: "span.event",
			wantNeedle:  sabotageAccessToken,
			stripped:    true,
		},
	}

	for _, tc := range rawFaults {
		t.Run("raw/"+tc.name, func(t *testing.T) {
			p, mem := rawHTTPFixture(t)
			serveWithSabotage(t, p, callbackPath, tc.inject)
			findings := checkHTTPHandlerSpans(mem.GetSpans(), canaries)
			assertCaught(t, findings, tc.wantSurface, tc.wantNeedle)
		})
		t.Run("filtered/"+tc.name, func(t *testing.T) {
			p, mem, _ := httpFixture(t)
			serveWithSabotage(t, p, callbackPath, tc.inject)
			findings := checkHTTPHandlerSpans(mem.GetSpans(), canaries)
			if tc.stripped {
				telemetrytest.AssertNoCanaryLeaks(t, findings)
			} else {
				assertCaught(t, findings, tc.wantSurface, tc.wantNeedle)
			}
		})
	}

	// Vacuous-pass sabotage: zero spans must fail checkHTTPHandlerSpans.
	t.Run("empty spans fails gate", func(t *testing.T) {
		assertCaught(t, checkHTTPHandlerSpans(nil, canaries), "span.empty", "")
	})
}

// Self-sabotage gate for financial-PII and OAuth leaks over the real OTLP/HTTP export path:
// injects account numbers, sort codes, IBANs, balances, transaction descriptions, payee names,
// account IDs, emails and OAuth tokens into spans and metrics exported to telemetrytest.Sink and
// proves telemetrytest.CheckSink catches every fault.
func TestPrivacyCanarySelfSabotageFinancialPIISpansAndMetricsOTLP(t *testing.T) {
	canaries := allPrivacyCanaries()

	exportFiltered := func(t *testing.T, emit func(ctx context.Context, p *Providers)) *telemetrytest.Sink {
		t.Helper()
		sink := telemetrytest.New(t)
		ctx := context.Background()
		p, err := Setup(ctx, config.Config{OTLPEndpoint: sink.URL(), Environment: "test", LogLevel: slog.LevelInfo}, serveID)
		if err != nil {
			t.Fatal(err)
		}
		emit(ctx, p)
		if err := p.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		return sink
	}

	exportUnfilteredTrace := func(t *testing.T, res *resource.Resource, emit func(ctx context.Context, tr trace.Tracer)) *telemetrytest.Sink {
		t.Helper()
		sink := telemetrytest.New(t)
		ctx := context.Background()
		tx, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(sink.URL()+"/v1/traces"))
		if err != nil {
			t.Fatal(err)
		}
		opts := []sdktrace.TracerProviderOption{sdktrace.WithSyncer(tx)}
		if res != nil {
			opts = append(opts, sdktrace.WithResource(res))
		}
		tp := sdktrace.NewTracerProvider(opts...)
		emit(ctx, tp.Tracer("sabotage"))
		if err := tp.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		return sink
	}

	// Seeded financial-PII faults that survive filteringExporter because they sit in allowed span
	// fields (name, db.query.text, finstore.source, url.path, finstore.count): CheckSink MUST catch
	// every one through real Setup + OTLP export.
	allowedSpanFaults := []struct {
		name        string
		emit        func(ctx context.Context, p *Providers)
		wantSurface string
		wantNeedle  string
	}{
		{
			name: "account number in span name",
			emit: func(ctx context.Context, p *Providers) {
				_, s := p.Tracer(semconv.ServiceName).Start(ctx, "sync.account."+sabotageAccountNumber)
				s.End()
			},
			wantSurface: "span.name",
			wantNeedle:  sabotageAccountNumber,
		},
		{
			name: "sort code in db.query.text",
			emit: func(ctx context.Context, p *Providers) {
				_, s := p.Tracer(semconv.ServiceName).Start(ctx, "db.query")
				s.SetAttributes(attribute.String(semconv.SpanDBQueryText, "SELECT * FROM core.account WHERE sort_code = '"+sabotageSortCode+"'"))
				s.End()
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageSortCode,
		},
		{
			name: "iban in finstore.source",
			emit: func(ctx context.Context, p *Providers) {
				_, s := p.Tracer(semconv.ServiceName).Start(ctx, semconv.SpanSyncRun)
				s.SetAttributes(attribute.String(semconv.SpanSource, sabotageIBAN))
				s.End()
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageIBAN,
		},
		{
			name: "numeric balance in finstore.count",
			emit: func(ctx context.Context, p *Providers) {
				_, s := p.Tracer(semconv.ServiceName).Start(ctx, semconv.SpanSyncRun)
				s.SetAttributes(attribute.Int64(semconv.SpanCount, sabotageBalanceMinor))
				s.End()
			},
			wantSurface: "span.attr",
			wantNeedle:  "9876543",
		},
		{
			name: "transaction description in uppercased span name like otelpgx",
			emit: func(ctx context.Context, p *Providers) {
				_, s := p.Tracer(semconv.ServiceName).Start(ctx, "SELECT "+strings.ToUpper(sabotageDescription))
				s.End()
			},
			wantSurface: "span.name",
			wantNeedle:  sabotageDescription,
		},
		{
			name: "payee name in url.path",
			emit: func(ctx context.Context, p *Providers) {
				_, s := p.Tracer(semconv.ServiceName).Start(ctx, "GET /payees")
				s.SetAttributes(attribute.String(semconv.SpanURLPath, "/payees/"+url.PathEscape(sabotagePayee)))
				s.End()
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotagePayee,
		},
		{
			name: "bank account id in url.full path",
			emit: func(ctx context.Context, p *Providers) {
				_, s := p.Tracer(semconv.ServiceName).Start(ctx, "GET /accounts/{id}")
				s.SetAttributes(attribute.String(semconv.SpanURLFull, "https://api.example.test/accounts/"+sabotageAccountID))
				s.End()
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageAccountID,
		},
	}

	for _, tc := range allowedSpanFaults {
		t.Run("otlp-span/"+tc.name, func(t *testing.T) {
			sink := exportFiltered(t, tc.emit)
			findings := telemetrytest.CheckSink(sink, canaries, telemetrytest.RequireSpans())
			assertCaught(t, findings, tc.wantSurface, tc.wantNeedle)
		})
	}

	// Seeded faults simulating a weakened or bypassed filteringExporter over OTLP:
	// pgx.query.parameters, gen_ai.tool.call.result, span status, span events, span links and
	// resource attributes.
	bypassedSpanFaults := []struct {
		name        string
		res         *resource.Resource
		emit        func(ctx context.Context, tr trace.Tracer)
		wantSurface string
		wantNeedle  string
	}{
		{
			name: "pgx.query.parameters carrying account number and balance",
			emit: func(ctx context.Context, tr trace.Tracer) {
				_, s := tr.Start(ctx, "db.query")
				s.SetAttributes(attribute.String("pgx.query.parameters", sabotageAccountNumber+","+sabotageBalance))
				s.End()
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotageBalance,
		},
		{
			name: "gen_ai.tool.call.result carrying payee and description",
			emit: func(ctx context.Context, tr trace.Tracer) {
				_, s := tr.Start(ctx, semconv.SpanMCPToolsCallPrefix+semconv.MCPToolSearchTransactions)
				s.SetAttributes(attribute.String("gen_ai.tool.call.result", sabotagePayee+": "+sabotageDescription))
				s.End()
			},
			wantSurface: "span.attr",
			wantNeedle:  sabotagePayee,
		},
		{
			name: "unfiltered span status quoting iban",
			emit: func(ctx context.Context, tr trace.Tracer) {
				_, s := tr.Start(ctx, "db.query")
				s.SetStatus(codes.Error, "invalid input syntax for type integer: "+sabotageIBAN)
				s.End()
			},
			wantSurface: "span.status",
			wantNeedle:  sabotageIBAN,
		},
		{
			name: "unfiltered span event quoting sort code and description",
			emit: func(ctx context.Context, tr trace.Tracer) {
				_, s := tr.Start(ctx, "db.query")
				s.RecordError(errors.New("row rejected: " + sabotageSortCode + " " + sabotageDescription))
				s.End()
			},
			wantSurface: "span.event",
			wantNeedle:  sabotageSortCode,
		},
		{
			name: "unfiltered span link carrying oauth refresh token",
			emit: func(ctx context.Context, tr trace.Tracer) {
				_, parent := tr.Start(ctx, "parent")
				parent.End()
				_, s := tr.Start(ctx, "child", trace.WithLinks(trace.Link{
					SpanContext: parent.SpanContext(),
					Attributes:  []attribute.KeyValue{attribute.String("oauth.refresh_token", sabotageRefreshToken)},
				}))
				s.End()
			},
			wantSurface: "span.link",
			wantNeedle:  sabotageRefreshToken,
		},
		{
			name: "resource attribute carrying client secret",
			res:  resource.NewSchemaless(attribute.String("finstore.secret", sabotageClientSecret)),
			emit: func(ctx context.Context, tr trace.Tracer) {
				_, s := tr.Start(ctx, "work")
				s.End()
			},
			wantSurface: "span.resource",
			wantNeedle:  sabotageClientSecret,
		},
	}

	for _, tc := range bypassedSpanFaults {
		t.Run("otlp-bypassed/"+tc.name, func(t *testing.T) {
			sink := exportUnfilteredTrace(t, tc.res, tc.emit)
			findings := telemetrytest.CheckSink(sink, canaries, telemetrytest.RequireSpans())
			assertCaught(t, findings, tc.wantSurface, tc.wantNeedle)
		})
	}

	// Seeded metric attribute leaks through real Setup + OTLP /v1/metrics.
	t.Run("otlp-metric/financial PII and oauth token in metric attributes", func(t *testing.T) {
		sink := exportFiltered(t, func(ctx context.Context, p *Providers) {
			c, err := p.Meter.Int64Counter("finstore.sabotage.calls")
			if err != nil {
				t.Fatal(err)
			}
			c.Add(ctx, 1, otelmetric.WithAttributes(
				attribute.String(semconv.AttrAccount, sabotageAccountNumber),
				attribute.String(semconv.AttrSource, sabotagePayee),
				attribute.String("token", sabotageAccessToken),
			))
		})
		findings := telemetrytest.CheckSink(sink, canaries, telemetrytest.RequireMetrics())
		assertCaught(t, findings, "metric.attr", sabotageAccountNumber)
		assertCaught(t, findings, "metric.attr", sabotagePayee)
		assertCaught(t, findings, "metric.attr", sabotageAccessToken)
	})

	t.Run("otlp-metric/financial balance and account number recorded as metric measurements", func(t *testing.T) {
		sink := exportFiltered(t, func(ctx context.Context, p *Providers) {
			g, err := p.Meter.Float64Gauge("finstore.sabotage.balance")
			if err != nil {
				t.Fatal(err)
			}
			g.Record(ctx, 98765.43)
			c, err := p.Meter.Int64Counter("finstore.sabotage.account_value")
			if err != nil {
				t.Fatal(err)
			}
			c.Add(ctx, 84920173)
		})
		findings := telemetrytest.CheckSink(sink, canaries, telemetrytest.RequireMetrics())
		assertCaught(t, findings, "metric.value", sabotageBalance)
		assertCaught(t, findings, "metric.value", sabotageAccountNumber)
	})
}

type sabotageLogValuer struct{ secret string }

func (v sabotageLogValuer) LogValue() slog.Value { return slog.StringValue(v.secret) }

// Self-sabotage gate for log paths (both JSON stderr and OTLP /v1/logs): proves that
// NewLogger's allow-list strips disallowed keys carrying OAuth secrets and financial PII, and that
// CheckLogOutput and CheckSink catch every seeded leak in message bodies, allowed fields and
// bypassed-filter attributes.
func TestPrivacyCanarySelfSabotageLogPaths(t *testing.T) {
	canaries := allPrivacyCanaries()

	// Control: disallowed keys carrying OAuth secrets and financial PII are dropped by NewLogger's
	// allow-list before reaching either stderr JSON or OTLP /v1/logs.
	t.Run("allow-list strips disallowed oauth and financial PII keys on both sinks", func(t *testing.T) {
		sink := telemetrytest.New(t)
		ctx := context.Background()
		p, err := Setup(ctx, config.Config{OTLPEndpoint: sink.URL(), Environment: "test", LogLevel: slog.LevelInfo}, serveID)
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		l := NewLogger(&stderr, slog.LevelInfo, p.LogHandler).
			With(semconv.LogSource, "monzo", "access_token", sabotageAccessToken, "iban", sabotageIBAN).
			WithGroup("req").
			With(semconv.LogEndpoint, "/callback/monzo", "code", sabotageOAuthCode, "sort_code", sabotageSortCode)
		l.InfoContext(ctx, "sync finished",
			semconv.LogStatus, 200,
			"oauth_state", sabotageOAuthState,
			"refresh_token", sabotageRefreshToken,
			"client_secret", sabotageClientSecret,
			"authorization", "Bearer "+sabotageBearer,
			"account_number", sabotageAccountNumber,
			"balance", sabotageBalance,
			"description", sabotageDescription,
			"payee", sabotagePayee,
			"email", sabotageEmail,
			"lazy", sabotageLogValuer{secret: sabotageCookie},
			slog.Group("bank", slog.String("account_id", sabotageAccountID)),
		)
		if err := p.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		telemetrytest.AssertNoCanaryLeaks(t, telemetrytest.CheckLogOutput(stderr.String(), canaries))
		telemetrytest.AssertNoCanaryLeaks(t, telemetrytest.CheckSink(sink, canaries, telemetrytest.RequireLogs()))
	})

	// Seeded leaks into surfaces the allow-list cannot strip (message body and allowed log fields):
	// both CheckLogOutput (stderr JSON) and CheckSink (OTLP /v1/logs) must catch every fault.
	allowedLogFaults := []struct {
		name        string
		emit        func(ctx context.Context, l *slog.Logger)
		wantSurface string
		wantNeedle  string
	}{
		{
			name: "oauth code and state in log message body",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.InfoContext(ctx, "callback code="+sabotageOAuthCode+" state="+sabotageOAuthState, semconv.LogSource, "monzo")
			},
			wantSurface: "log.body",
			wantNeedle:  sabotageOAuthCode,
		},
		{
			name: "oauth query in allowed endpoint field",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.InfoContext(ctx, "http request", semconv.LogEndpoint, "/callback/monzo?code="+url.QueryEscape(sabotageOAuthEncoded)+"&state="+sabotageOAuthState)
			},
			wantSurface: "log.attr",
			wantNeedle:  sabotageOAuthEncoded,
		},
		{
			name: "oauth state logged under allowed state field",
			emit: func(ctx context.Context, l *slog.Logger) {
				// semconv.LogState ("state") is allow-listed for consent/reconciliation state, so an
				// OAuth state value logged under that key bypasses filterHandler and must be caught here.
				l.InfoContext(ctx, "callback", semconv.LogState, sabotageOAuthState)
			},
			wantSurface: "log.attr",
			wantNeedle:  sabotageOAuthState,
		},
		{
			name: "account number in allowed account field",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.InfoContext(ctx, "reconcile", semconv.LogAccount, sabotageAccountNumber)
			},
			wantSurface: "log.attr",
			wantNeedle:  sabotageAccountNumber,
		},
		{
			name: "sort code in allowed source field",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.InfoContext(ctx, "import", semconv.LogSource, sabotageSortCode)
			},
			wantSurface: "log.attr",
			wantNeedle:  sabotageSortCode,
		},
		{
			name: "iban in log message body",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.WarnContext(ctx, "statement rejected for "+sabotageIBAN, semconv.LogSource, "truelayer")
			},
			wantSurface: "log.body",
			wantNeedle:  sabotageIBAN,
		},
		{
			name: "numeric balance in allowed count field",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.InfoContext(ctx, "balance check", semconv.LogCount, sabotageBalanceMinor)
			},
			wantSurface: "log.attr",
			wantNeedle:  "9876543",
		},
		{
			name: "transaction description in allowed args field",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.InfoContext(ctx, "mcp tool call", semconv.LogArgs, `{"row":"`+sabotageDescription+`"}`)
			},
			wantSurface: "log.attr",
			wantNeedle:  sabotageDescription,
		},
		{
			name: "payee name in allowed sql field",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.InfoContext(ctx, "mcp tool call", semconv.LogSQL, "SELECT '"+sabotagePayee+"'")
			},
			wantSurface: "log.attr",
			wantNeedle:  sabotagePayee,
		},
		{
			name: "signed-in email in allowed peer field under WithGroup",
			emit: func(ctx context.Context, l *slog.Logger) {
				l.WithGroup("req").InfoContext(ctx, "http request", semconv.LogPeer, sabotageEmail)
			},
			wantSurface: "log.attr",
			wantNeedle:  sabotageEmail,
		},
	}

	for _, tc := range allowedLogFaults {
		t.Run("allowed-surface/"+tc.name, func(t *testing.T) {
			sink := telemetrytest.New(t)
			ctx := context.Background()
			p, err := Setup(ctx, config.Config{OTLPEndpoint: sink.URL(), Environment: "test", LogLevel: slog.LevelInfo}, serveID)
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			l := NewLogger(&stderr, slog.LevelInfo, p.LogHandler)
			tc.emit(ctx, l)
			if err := p.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			assertCaught(t, telemetrytest.CheckLogOutput(stderr.String(), canaries), tc.wantSurface, tc.wantNeedle)
			assertCaught(t, telemetrytest.CheckSink(sink, canaries, telemetrytest.RequireLogs()), tc.wantSurface, tc.wantNeedle)
		})
	}

	// slog.NewJSONHandler emits duplicate keys when With and the log call share a key;
	// CheckLogOutput must inspect every occurrence rather than collapsing keys into a map.
	t.Run("allowed-surface/duplicate allowed account key from slog With overwritten by clean value", func(t *testing.T) {
		var stderr bytes.Buffer
		l := NewLogger(&stderr, slog.LevelInfo)
		l.With(semconv.LogAccount, sabotageAccountNumber).Info("sync", semconv.LogAccount, "clean")
		assertCaught(t, telemetrytest.CheckLogOutput(stderr.String(), canaries), "log.attr", sabotageAccountNumber)
	})

	// Seeded fault simulating a weakened/bypassed filterHandler: disallowed keys carrying OAuth
	// tokens and financial PII must still be caught on both stderr JSON and OTLP /v1/logs.
	t.Run("bypassed-filter/disallowed keys caught on stderr and OTLP", func(t *testing.T) {
		sink := telemetrytest.New(t)
		ctx := context.Background()
		lx, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(sink.URL()+"/v1/logs"))
		if err != nil {
			t.Fatal(err)
		}
		lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(lx)))
		var stderr bytes.Buffer
		unfiltered := slog.New(fanOut{
			slog.NewJSONHandler(&stderr, &slog.HandlerOptions{Level: slog.LevelInfo}),
			newOTelHandler(lp.Logger(semconv.ServiceName), slog.LevelInfo),
		})
		unfiltered.InfoContext(ctx, "sabotage",
			"access_token", sabotageAccessToken,
			"account_number", sabotageAccountNumber,
			"iban", sabotageIBAN,
			"balance", sabotageBalance,
			"payee", sabotagePayee,
		)
		if err := lp.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		stderrFindings := telemetrytest.CheckLogOutput(stderr.String(), canaries)
		otlpFindings := telemetrytest.CheckSink(sink, canaries, telemetrytest.RequireLogs())
		for _, want := range []string{sabotageAccessToken, sabotageAccountNumber, sabotageIBAN, sabotageBalance, sabotagePayee} {
			assertCaught(t, stderrFindings, "log.attr", want)
			assertCaught(t, otlpFindings, "log.attr", want)
		}
	})

	// Vacuous-pass sabotage: empty log output must fail the gate.
	t.Run("empty log output fails gate", func(t *testing.T) {
		assertCaught(t, telemetrytest.CheckLogOutput("", canaries), "log.empty", "")
	})
}
