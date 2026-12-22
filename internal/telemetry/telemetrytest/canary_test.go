package telemetrytest

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/rknightion/finstore/internal/semconv"
)

func hasSurface(findings []CanaryFinding, surface string) bool {
	for _, f := range findings {
		if f.Surface == surface {
			return true
		}
	}
	return false
}

func hasFindingContaining(findings []CanaryFinding, surface, needle string) bool {
	for _, f := range findings {
		if f.Surface == surface && strings.Contains(f.Detail, needle) {
			return true
		}
	}
	return false
}

func postOTLP(t *testing.T, sink *Sink, path string, msg proto.Message) {
	t.Helper()
	b, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(sink.URL()+path, "application/x-protobuf", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestCheckSpanStubsCatchesEverySeededSurface(t *testing.T) {
	const (
		oauthCode   = "CANARY-OAUTH-CODE-7c2x/+=1"
		oauthState  = "CANARY-OAUTH-STATE-91ay"
		accountNo   = "84920173"
		sortCode    = "10-20-30"
		iban        = "GB00TEST10203084920173"
		balance     = "98765.43"
		description = "SYNTHETIC-TXN-DESC-9x7q"
		payee       = "SYNTHETIC-PAYEE-CORP-4k2m"
		email       = "canary-user-8e3z@example.invalid"
	)
	canaries := []string{oauthCode, oauthState, accountNo, sortCode, iban, balance, description, payee, email}

	clean := tracetest.SpanStubs{{
		Name: "GET /callback/monzo",
		Attributes: []attribute.KeyValue{
			attribute.String(semconv.SpanHTTPRequestMethod, "GET"),
			attribute.String(semconv.SpanURLPath, "/callback/monzo"),
			attribute.String(semconv.SpanURLFull, "https://api.example.test/v1/accounts"),
			attribute.String(semconv.SpanSource, "monzo"),
		},
		Status: sdktrace.Status{Code: codes.Ok},
	}}
	if got := CheckSpanStubs(clean, canaries); len(got) != 0 {
		t.Fatalf("clean span produced findings: %v", got)
	}

	cases := []struct {
		name        string
		spans       tracetest.SpanStubs
		wantSurface string
		wantCanary  string
	}{
		{
			name:        "empty spans fails instead of passing vacuously",
			spans:       nil,
			wantSurface: "span.empty",
		},
		{
			name: "oauth code in span name",
			spans: tracetest.SpanStubs{{
				Name: "GET /callback/monzo?code=" + oauthCode,
			}},
			wantSurface: "span.name",
			wantCanary:  oauthCode,
		},
		{
			name: "url-encoded oauth code in url.query with surrounding percent",
			spans: tracetest.SpanStubs{{
				Name: "GET /callback/monzo",
				Attributes: []attribute.KeyValue{
					attribute.String("url.query", "pct=100%&code="+url.QueryEscape(oauthCode)+"&state="+oauthState),
				},
			}},
			wantSurface: "span.attr",
			wantCanary:  oauthCode,
		},
		{
			name: "disallowed url.query key even without canary value",
			spans: tracetest.SpanStubs{{
				Name:       "GET /callback/monzo",
				Attributes: []attribute.KeyValue{attribute.String("url.query", "plain=1")},
			}},
			wantSurface: "span.attr_disallowed",
			wantCanary:  "url.query",
		},
		{
			name: "non-bare url.full with query even without canary value",
			spans: tracetest.SpanStubs{{
				Name:       "GET /accounts",
				Attributes: []attribute.KeyValue{attribute.String(semconv.SpanURLFull, "https://api.example.test/v1?x=1")},
			}},
			wantSurface: "span.url_full_unsafe",
		},
		{
			name: "signed-in email in string-slice header attribute",
			spans: tracetest.SpanStubs{{
				Name: "GET /",
				Attributes: []attribute.KeyValue{
					attribute.StringSlice("http.request.header.x-auth-request-email", []string{email}),
				},
			}},
			wantSurface: "span.attr",
			wantCanary:  email,
		},
		{
			name: "numeric account number in int64 attribute",
			spans: tracetest.SpanStubs{{
				Name:       "sync.run",
				Attributes: []attribute.KeyValue{attribute.Int64(semconv.SpanCount, 84920173)},
			}},
			wantSurface: "span.attr",
			wantCanary:  accountNo,
		},
		{
			name: "numeric balance in float64 attribute",
			spans: tracetest.SpanStubs{{
				Name:       "sync.run",
				Attributes: []attribute.KeyValue{attribute.Float64(semconv.SpanCount, 98765.43)},
			}},
			wantSurface: "span.attr",
			wantCanary:  balance,
		},
		{
			name: "sort code in attribute key",
			spans: tracetest.SpanStubs{{
				Name:       "sync.run",
				Attributes: []attribute.KeyValue{attribute.String("leaked."+sortCode, "v")},
			}},
			wantSurface: "span.attr_key",
			wantCanary:  sortCode,
		},
		{
			name: "case-folded iban in status description",
			spans: tracetest.SpanStubs{{
				Name:   "sync.run",
				Status: sdktrace.Status{Code: codes.Error, Description: "bad row " + strings.ToLower(iban)},
			}},
			wantSurface: "span.status",
			wantCanary:  iban,
		},
		{
			name: "transaction description in span event",
			spans: tracetest.SpanStubs{{
				Name: "sync.run",
				Events: []sdktrace.Event{{
					Name:       "exception",
					Attributes: []attribute.KeyValue{attribute.String("exception.message", "failed on "+description)},
				}},
			}},
			wantSurface: "span.event",
			wantCanary:  description,
		},
		{
			name: "payee name in span link attribute",
			spans: tracetest.SpanStubs{{
				Name: "sync.run",
				Links: []sdktrace.Link{{
					SpanContext: trace.SpanContext{},
					Attributes:  []attribute.KeyValue{attribute.String(semconv.SpanSource, payee)},
				}},
			}},
			wantSurface: "span.link",
			wantCanary:  payee,
		},
		{
			name: "oauth state in resource attribute",
			spans: tracetest.SpanStubs{{
				Name:     "sync.run",
				Resource: resource.NewSchemaless(attribute.String("env.leak", oauthState)),
			}},
			wantSurface: "span.resource",
			wantCanary:  oauthState,
		},
		{
			name: "payee in instrumentation scope",
			spans: tracetest.SpanStubs{{
				Name:                 "sync.run",
				InstrumentationScope: instrumentation.Scope{Name: payee},
			}},
			wantSurface: "span.scope",
			wantCanary:  payee,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckSpanStubs(tc.spans, canaries)
			if tc.wantCanary != "" {
				if !hasFindingContaining(got, tc.wantSurface, tc.wantCanary) {
					t.Fatalf("got findings %v, want surface %q mentioning %q", got, tc.wantSurface, tc.wantCanary)
				}
			} else if !hasSurface(got, tc.wantSurface) {
				t.Fatalf("got findings %v, want surface %q", got, tc.wantSurface)
			}
		})
	}

	if got := CheckSpanStubs(clean, nil); !hasSurface(got, "canary.empty") {
		t.Fatalf("empty canaries = %v, want canary.empty", got)
	}
	if got := CheckSpanStubs(clean, []string{oauthCode, ""}); !hasSurface(got, "canary.empty") {
		t.Fatalf("blank canary entry = %v, want canary.empty", got)
	}
}

func TestCheckLogOutputCatchesEverySeededSurface(t *testing.T) {
	const (
		oauthCode   = "CANARY-OAUTH-CODE&7c2x"
		accountNo   = "84920173"
		sortCode    = "10-20-30"
		iban        = "GB00TEST10203084920173"
		balance     = "98765.43"
		description = "SYNTHETIC-TXN-DESC-9x7q"
		payee       = "SYNTHETIC-PAYEE-CORP-4k2m"
	)
	canaries := []string{oauthCode, accountNo, sortCode, iban, balance, description, payee}

	// Valid hex trace_id and span_id must not trigger false positives on numeric canaries.
	clean := `{"time":"2026-12-08T00:00:00Z","level":"INFO","msg":"http request","trace_id":"0af7651916cd43dd849201731c80319c","span_id":"b7ad6b7169203331","endpoint":"/callback/monzo","status":303}` + "\n"
	if got := CheckLogOutput(clean, canaries); len(got) != 0 {
		t.Fatalf("clean log produced findings: %v", got)
	}

	cases := []struct {
		name        string
		raw         string
		wantSurface string
		wantCanary  string
	}{
		{
			name:        "empty log output fails",
			raw:         "   \n",
			wantSurface: "log.empty",
		},
		{
			name:        "json-escaped oauth code in msg body",
			raw:         `{"level":"INFO","msg":"callback code=CANARY-OAUTH-CODE\u00267c2x"}` + "\n",
			wantSurface: "log.body",
			wantCanary:  oauthCode,
		},
		{
			name:        "integer account number in json attribute",
			raw:         `{"level":"INFO","msg":"sync","account_number":84920173}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  accountNo,
		},
		{
			name:        "float balance in nested json group",
			raw:         `{"level":"INFO","msg":"sync","req":{"balance":98765.43}}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  balance,
		},
		{
			name:        "sort code in json array",
			raw:         `{"level":"INFO","msg":"sync","items":["ok","10-20-30"]}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  sortCode,
		},
		{
			name:        "payee in non-hex trace_id field is still caught",
			raw:         `{"level":"INFO","msg":"sync","trace_id":"SYNTHETIC-PAYEE-CORP-4k2m"}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  payee,
		},
		{
			name:        "iban in plain-text non-json log line",
			raw:         "plain stderr error mentioning " + iban + "\n",
			wantSurface: "log.raw",
			wantCanary:  iban,
		},
		{
			name:        "description in json key name",
			raw:         `{"level":"INFO","msg":"sync","SYNTHETIC-TXN-DESC-9x7q":"x"}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  description,
		},
		{
			name:        "duplicate json attribute key with earlier canary overwritten by later clean value",
			raw:         `{"level":"INFO","msg":"sync","account":"84920173","account":"clean"}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  accountNo,
		},
		{
			name:        "duplicate json msg key with earlier canary overwritten by later clean value",
			raw:         `{"level":"INFO","msg":"callback CANARY-OAUTH-CODE\u00267c2x","msg":"clean"}` + "\n",
			wantSurface: "log.body",
			wantCanary:  oauthCode,
		},
		{
			name:        "duplicate nested json group with earlier canary overwritten by later clean group",
			raw:         `{"level":"INFO","msg":"sync","req":{"account":"GB00TEST10203084920173"},"req":{"account":"clean"}}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  iban,
		},
		{
			name:        "duplicate trace_id key with earlier canary followed by valid hex trace_id",
			raw:         `{"level":"INFO","msg":"sync","trace_id":"SYNTHETIC-PAYEE-CORP-4k2m","trace_id":"0af7651916cd43dd8448eb211c80319c"}` + "\n",
			wantSurface: "log.attr",
			wantCanary:  payee,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckLogOutput(tc.raw, canaries)
			if tc.wantCanary != "" {
				if !hasFindingContaining(got, tc.wantSurface, tc.wantCanary) {
					t.Fatalf("got findings %v, want surface %q mentioning %q", got, tc.wantSurface, tc.wantCanary)
				}
			} else if !hasSurface(got, tc.wantSurface) {
				t.Fatalf("got findings %v, want surface %q", got, tc.wantSurface)
			}
		})
	}
}

// A timestamp's nanoseconds are digits that can spell an account number by chance. Only a "time"
// that is a timestamp is left out of the check.
func TestCheckLogOutputIgnoresTheTimestampOnly(t *testing.T) {
	canaries := []string{"84920173"}
	clean := `{"time":"2026-12-22T20:23:00.384920173Z","level":"INFO","msg":"sync","count":1}` + "\n"
	if got := CheckLogOutput(clean, canaries); len(got) != 0 {
		t.Errorf("clean log produced findings: %v", got)
	}
	for _, raw := range []string{
		`{"time":"acc 84920173","level":"INFO","msg":"sync"}`,
		`{"time":84920173,"level":"INFO","msg":"sync"}`,
		`{"level":"INFO","msg":"sync","req":{"time":"2026-12-22T20:23:00.384920173Z"}}`,
		`{"time":"acc 84920173","time":"2026-12-22T20:23:00Z","level":"INFO","msg":"sync"}`,
	} {
		if got := CheckLogOutput(raw, canaries); !hasFindingContaining(got, "log.attr", "84920173") {
			t.Errorf("%s: findings %v, want the canary caught", raw, got)
		}
	}
}

func TestCheckMetricsCatchesSeededLeaksAndEmptyMetrics(t *testing.T) {
	const (
		accountNo = "84920173"
		balance   = "98765.43"
		payee     = "SYNTHETIC-PAYEE-CORP-4k2m"
	)
	canaries := []string{accountNo, balance, payee}

	if got := CheckMetrics(&metricdata.ResourceMetrics{}, canaries); !hasSurface(got, "metric.empty") {
		t.Fatalf("empty metrics = %v, want metric.empty", got)
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	c, err := mp.Meter("test").Int64Counter("finstore.test.counter")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(context.Background(), 1)
	var cleanRM metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &cleanRM); err != nil {
		t.Fatal(err)
	}
	if got := CheckMetrics(&cleanRM, canaries); len(got) != 0 {
		t.Fatalf("clean metrics produced findings: %v", got)
	}

	c.Add(context.Background(), 1, otelmetric.WithAttributes(attribute.String("account", accountNo), attribute.String("payee", payee)))
	var leakyRM metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &leakyRM); err != nil {
		t.Fatal(err)
	}
	got := CheckMetrics(&leakyRM, canaries)
	if !hasFindingContaining(got, "metric.attr", accountNo) || !hasFindingContaining(got, "metric.attr", payee) {
		t.Fatalf("leaky metrics findings = %v, want both accountNo and payee", got)
	}

	t.Run("numeric financial balance and account number in metric measurements", func(t *testing.T) {
		r2 := sdkmetric.NewManualReader()
		mp2 := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r2))
		t.Cleanup(func() { _ = mp2.Shutdown(context.Background()) })
		meter := mp2.Meter("test")

		g, err := meter.Float64Gauge("finstore.test.balance")
		if err != nil {
			t.Fatal(err)
		}
		g.Record(context.Background(), 98765.43)

		sum, err := meter.Int64Counter("finstore.test.account_total")
		if err != nil {
			t.Fatal(err)
		}
		sum.Add(context.Background(), 84920173)

		hist, err := meter.Float64Histogram("finstore.test.amount")
		if err != nil {
			t.Fatal(err)
		}
		hist.Record(context.Background(), 98765.43)

		var rm metricdata.ResourceMetrics
		if err := r2.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		findings := CheckMetrics(&rm, canaries)
		if !hasFindingContaining(findings, "metric.value", balance) {
			t.Errorf("balance measurement not caught in %v", findings)
		}
		if !hasFindingContaining(findings, "metric.value", accountNo) {
			t.Errorf("account number sum measurement not caught in %v", findings)
		}
	})
}

func TestCheckSinkCatchesEverySeededOTLPSurface(t *testing.T) {
	const (
		oauthCode   = "CANARY-OAUTH-CODE-7c2x"
		accountNo   = "84920173"
		balance     = "98765.43"
		description = "SYNTHETIC-TXN-DESC-9x7q"
		payee       = "SYNTHETIC-PAYEE-CORP-4k2m"
	)
	canaries := []string{oauthCode, accountNo, balance, description, payee}

	t.Run("empty sink fails", func(t *testing.T) {
		sink := New(t)
		if got := CheckSink(sink, canaries); !hasSurface(got, "otlp.empty") {
			t.Fatalf("empty sink = %v, want otlp.empty", got)
		}
	})

	t.Run("numeric int64 and double leaks in OTLP spans and logs are caught despite protobuf binary encoding", func(t *testing.T) {
		sink := New(t)
		postOTLP(t, sink, "/v1/traces", &coltrace.ExportTraceServiceRequest{
			ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: &resourcepb.Resource{},
				ScopeSpans: []*tracepb.ScopeSpans{{
					Spans: []*tracepb.Span{{
						Name: "sync.run",
						Attributes: []*commonpb.KeyValue{
							{Key: semconv.SpanCount, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 84920173}}},
						},
						Events: []*tracepb.Span_Event{{
							Name: "exception",
							Attributes: []*commonpb.KeyValue{
								{Key: "balance", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 98765.43}}},
							},
						}},
						Links: []*tracepb.Span_Link{{
							Attributes: []*commonpb.KeyValue{
								{Key: semconv.SpanSource, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: payee}}},
							},
						}},
					}},
				}},
			}},
		})
		postOTLP(t, sink, "/v1/logs", &collogs.ExportLogsServiceRequest{
			ResourceLogs: []*logspb.ResourceLogs{{
				ScopeLogs: []*logspb.ScopeLogs{{
					LogRecords: []*logspb.LogRecord{{
						Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "failed " + description}},
						Attributes: []*commonpb.KeyValue{{
							Key: "nested",
							Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{
								Values: []*commonpb.KeyValue{{
									Key:   "code",
									Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: oauthCode}},
								}},
							}}},
						}},
					}},
				}},
			}},
		})
		bal := 98765.43
		postOTLP(t, sink, "/v1/metrics", &colmetrics.ExportMetricsServiceRequest{
			ResourceMetrics: []*metricspb.ResourceMetrics{{
				ScopeMetrics: []*metricspb.ScopeMetrics{{
					Metrics: []*metricspb.Metric{
						{
							Name: "finstore.test",
							Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
								DataPoints: []*metricspb.NumberDataPoint{{
									Value: &metricspb.NumberDataPoint_AsInt{AsInt: 84920173},
									Attributes: []*commonpb.KeyValue{{
										Key:   "account",
										Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 84920173}},
									}},
								}},
							}},
						},
						{
							Name: "finstore.test.balance",
							Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{
								DataPoints: []*metricspb.NumberDataPoint{{
									Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: bal},
								}},
							}},
						},
						{
							Name: "finstore.test.hist",
							Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
								DataPoints: []*metricspb.HistogramDataPoint{{
									Count: 1,
									Sum:   &bal,
									Min:   &bal,
									Max:   &bal,
								}},
							}},
						},
					},
				}},
			}},
		})

		got := CheckSink(sink, canaries, RequireSpans(), RequireLogs(), RequireMetrics())
		for _, want := range []struct{ surface, canary string }{
			{"span.attr", accountNo},
			{"span.event", balance},
			{"span.link", payee},
			{"log.body", description},
			{"log.attr", oauthCode},
			{"metric.attr", accountNo},
			{"metric.value", accountNo},
			{"metric.value", balance},
		} {
			if !hasFindingContaining(got, want.surface, want.canary) {
				t.Errorf("missing finding (%s, %s) in %v", want.surface, want.canary, got)
			}
		}
	})

	t.Run("missing required signal fails", func(t *testing.T) {
		sink := New(t)
		postOTLP(t, sink, "/v1/traces", &coltrace.ExportTraceServiceRequest{
			ResourceSpans: []*tracepb.ResourceSpans{{
				ScopeSpans: []*tracepb.ScopeSpans{{
					Spans: []*tracepb.Span{{Name: "GET /{$}"}},
				}},
			}},
		})
		got := CheckSink(sink, canaries, RequireSpans(), RequireLogs(), RequireMetrics())
		if !hasSurface(got, "log.empty") || !hasSurface(got, "metric.empty") {
			t.Fatalf("missing required signals findings = %v, want log.empty and metric.empty", got)
		}
	})
}
