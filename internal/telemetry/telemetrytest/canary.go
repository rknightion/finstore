package telemetrytest

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/rknightion/finstore/internal/semconv"
)

// CanaryFinding describes one privacy canary violation: either a canary value
// reached an inspected telemetry surface, a disallowed span attribute survived,
// or an expected telemetry stream was empty (which would let a leak test pass
// vacuously).
type CanaryFinding struct {
	Surface string
	Detail  string
}

func (f CanaryFinding) String() string {
	return f.Surface + ": " + f.Detail
}

// AssertNoCanaryLeaks fails t for every finding in findings.
func AssertNoCanaryLeaks(t testing.TB, findings []CanaryFinding) {
	t.Helper()
	for _, f := range findings {
		t.Errorf("privacy canary finding: %s", f)
	}
}

// SpanCheckOption configures CheckSpanStubs and CheckSink span inspection.
type SpanCheckOption func(*spanCheckConfig)

type spanCheckConfig struct {
	checkAllowList bool
}

// WithoutSpanAllowList disables checking that every span attribute key is on
// semconv.IsSpanAttribute and that url.full carries no query, fragment or
// credentials. Use it only when a test deliberately inspects spans that carry
// non-allow-listed keys unrelated to the canary check.
func WithoutSpanAllowList() SpanCheckOption {
	return func(c *spanCheckConfig) { c.checkAllowList = false }
}

// SinkCheckOption configures CheckSink.
type SinkCheckOption func(*sinkCheckConfig)

type sinkCheckConfig struct {
	span           spanCheckConfig
	requireSpans   bool
	requireLogs    bool
	requireMetrics bool
}

// RequireSpans makes CheckSink fail when the sink received no spans.
func RequireSpans() SinkCheckOption {
	return func(c *sinkCheckConfig) { c.requireSpans = true }
}

// RequireLogs makes CheckSink fail when the sink received no log records.
func RequireLogs() SinkCheckOption {
	return func(c *sinkCheckConfig) { c.requireLogs = true }
}

// RequireMetrics makes CheckSink fail when the sink received no metric data points.
func RequireMetrics() SinkCheckOption {
	return func(c *sinkCheckConfig) { c.requireMetrics = true }
}

// WithSpanOptions applies SpanCheckOptions to CheckSink's span inspection.
func WithSpanOptions(opts ...SpanCheckOption) SinkCheckOption {
	return func(c *sinkCheckConfig) {
		for _, o := range opts {
			o(&c.span)
		}
	}
}

func validateCanaries(canaries []string) []CanaryFinding {
	if len(canaries) == 0 {
		return []CanaryFinding{{Surface: "canary.empty", Detail: "no canary values supplied"}}
	}
	var findings []CanaryFinding
	for i, c := range canaries {
		if c == "" {
			findings = append(findings, CanaryFinding{
				Surface: "canary.empty",
				Detail:  fmt.Sprintf("canary[%d] is empty", i),
			})
		}
	}
	return findings
}

// containsCanary reports whether text contains canary directly, case-folded,
// or in URL query/path-encoded form. Checking both unescaped text and escaped
// canary catches leaks even when surrounding text contains an unescaped '%'.
func containsCanary(text, canary string) bool {
	if text == "" || canary == "" {
		return false
	}
	lowerCanary := strings.ToLower(canary)
	if strings.Contains(strings.ToLower(text), lowerCanary) {
		return true
	}
	if q := strings.ToLower(url.QueryEscape(canary)); q != lowerCanary && strings.Contains(strings.ToLower(text), q) {
		return true
	}
	if p := strings.ToLower(url.PathEscape(canary)); p != lowerCanary && strings.Contains(strings.ToLower(text), p) {
		return true
	}
	if u, err := url.QueryUnescape(text); err == nil && u != text && strings.Contains(strings.ToLower(u), lowerCanary) {
		return true
	}
	if u, err := url.PathUnescape(text); err == nil && u != text && strings.Contains(strings.ToLower(u), lowerCanary) {
		return true
	}
	return false
}

func scanText(findings *[]CanaryFinding, surface, location, text string, canaries []string) {
	for _, c := range canaries {
		if containsCanary(text, c) {
			*findings = append(*findings, CanaryFinding{
				Surface: surface,
				Detail:  fmt.Sprintf("%s leaked canary %q", location, c),
			})
		}
	}
}

func attrValues(v attribute.Value) []string {
	switch v.Type() {
	case attribute.STRING:
		return []string{v.AsString()}
	case attribute.STRINGSLICE:
		return v.AsStringSlice()
	case attribute.INT64:
		return []string{strconv.FormatInt(v.AsInt64(), 10)}
	case attribute.INT64SLICE:
		in := v.AsInt64Slice()
		out := make([]string, len(in))
		for i, n := range in {
			out[i] = strconv.FormatInt(n, 10)
		}
		return out
	case attribute.FLOAT64:
		return []string{formatFloat(v.AsFloat64())}
	case attribute.FLOAT64SLICE:
		in := v.AsFloat64Slice()
		out := make([]string, len(in))
		for i, n := range in {
			out[i] = formatFloat(n)
		}
		return out
	case attribute.BOOL:
		return []string{strconv.FormatBool(v.AsBool())}
	case attribute.BOOLSLICE:
		in := v.AsBoolSlice()
		out := make([]string, len(in))
		for i, b := range in {
			out[i] = strconv.FormatBool(b)
		}
		return out
	default:
		return []string{v.String()}
	}
}

func isBareURLString(s string) bool {
	if s == "" || strings.ContainsAny(s, "?#") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && u.User == nil
}

func checkSpanAttrKey(findings *[]CanaryFinding, spanName, key string, vals []string, checkAllowList bool) {
	if !checkAllowList {
		return
	}
	if !semconv.IsSpanAttribute(key) {
		*findings = append(*findings, CanaryFinding{
			Surface: "span.attr_disallowed",
			Detail:  fmt.Sprintf("span %q carries disallowed attribute key %q", spanName, key),
		})
	}
	if key == semconv.SpanURLFull {
		for _, v := range vals {
			if !isBareURLString(v) {
				*findings = append(*findings, CanaryFinding{
					Surface: "span.url_full_unsafe",
					Detail:  fmt.Sprintf("span %q carries non-bare %s", spanName, semconv.SpanURLFull),
				})
			}
		}
	}
}

// CheckSpanStubs inspects every in-memory span's name, status description,
// attributes, events, links, resource and instrumentation scope for canary
// leaks and (unless WithoutSpanAllowList is passed) span allow-list violations.
// Passing zero spans is reported as a finding so a disabled tracer cannot pass
// a privacy test vacuously.
func CheckSpanStubs(spans tracetest.SpanStubs, canaries []string, opts ...SpanCheckOption) []CanaryFinding {
	cfg := spanCheckConfig{checkAllowList: true}
	for _, o := range opts {
		o(&cfg)
	}
	findings := validateCanaries(canaries)
	if len(findings) > 0 {
		return findings
	}
	if len(spans) == 0 {
		return []CanaryFinding{{Surface: "span.empty", Detail: "no spans recorded"}}
	}
	for _, s := range spans {
		scanText(&findings, "span.name", "span name", s.Name, canaries)
		scanText(&findings, "span.status", fmt.Sprintf("span %q status", s.Name), s.Status.Description, canaries)
		scanText(&findings, "span.scope", fmt.Sprintf("span %q scope name", s.Name), s.InstrumentationScope.Name, canaries)
		scanText(&findings, "span.scope", fmt.Sprintf("span %q scope version", s.Name), s.InstrumentationScope.Version, canaries)
		for _, kv := range s.Attributes {
			key := string(kv.Key)
			vals := attrValues(kv.Value)
			checkSpanAttrKey(&findings, s.Name, key, vals, cfg.checkAllowList)
			scanText(&findings, "span.attr_key", fmt.Sprintf("span %q attribute key", s.Name), key, canaries)
			for _, v := range vals {
				scanText(&findings, "span.attr", fmt.Sprintf("span %q attribute %q", s.Name, key), v, canaries)
			}
		}
		for _, ev := range s.Events {
			scanText(&findings, "span.event", fmt.Sprintf("span %q event name", s.Name), ev.Name, canaries)
			for _, kv := range ev.Attributes {
				key := string(kv.Key)
				scanText(&findings, "span.event", fmt.Sprintf("span %q event %q key", s.Name, ev.Name), key, canaries)
				for _, v := range attrValues(kv.Value) {
					scanText(&findings, "span.event", fmt.Sprintf("span %q event %q attribute %q", s.Name, ev.Name, key), v, canaries)
				}
			}
		}
		for _, l := range s.Links {
			for _, kv := range l.Attributes {
				key := string(kv.Key)
				vals := attrValues(kv.Value)
				checkSpanAttrKey(&findings, s.Name, key, vals, cfg.checkAllowList)
				scanText(&findings, "span.link", fmt.Sprintf("span %q link attribute key", s.Name), key, canaries)
				for _, v := range vals {
					scanText(&findings, "span.link", fmt.Sprintf("span %q link attribute %q", s.Name, key), v, canaries)
				}
			}
		}
		if s.Resource != nil {
			for _, kv := range s.Resource.Attributes() {
				key := string(kv.Key)
				scanText(&findings, "span.resource", fmt.Sprintf("span %q resource key", s.Name), key, canaries)
				for _, v := range attrValues(kv.Value) {
					scanText(&findings, "span.resource", fmt.Sprintf("span %q resource %q", s.Name, key), v, canaries)
				}
			}
		}
	}
	return findings
}

func isHexLen(s string, want int) bool {
	if len(s) != want {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func scanJSONObject(dec *json.Decoder, findings *[]CanaryFinding, path string, canaries []string) error {
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return err
		}
		k, ok := ktok.(string)
		if !ok {
			return fmt.Errorf("expected string key, got %T", ktok)
		}
		nextPath := k
		if path != "" {
			nextPath = path + "." + k
		}
		scanText(findings, "log.attr", fmt.Sprintf("log key %q", nextPath), k, canaries)

		vtok, err := dec.Token()
		if err != nil {
			return err
		}
		// Skip valid hex trace_id/span_id values added by traceIDHandler so a
		// numeric canary cannot collide with a random trace or span ID.
		if path == "" && (k == "trace_id" || k == "span_id") {
			if s, ok := vtok.(string); ok {
				want := 32
				if k == "span_id" {
					want = 16
				}
				if isHexLen(s, want) {
					continue
				}
			}
		}
		// Likewise the line's own timestamp, whose nanoseconds can spell a numeric canary.
		if path == "" && k == semconv.LogTime {
			if s, ok := vtok.(string); ok {
				if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
					continue
				}
			}
		}
		if path == "" && k == semconv.LogMsg {
			if s, ok := vtok.(string); ok {
				scanText(findings, "log.body", "log message", s, canaries)
				continue
			}
		}
		if err := scanJSONToken(dec, findings, nextPath, vtok, canaries); err != nil {
			return err
		}
	}
	end, err := dec.Token()
	if err != nil {
		return err
	}
	if end != json.Delim('}') {
		return fmt.Errorf("expected }, got %v", end)
	}
	return nil
}

func scanJSONToken(dec *json.Decoder, findings *[]CanaryFinding, path string, tok json.Token, canaries []string) error {
	switch x := tok.(type) {
	case json.Delim:
		switch x {
		case '{':
			return scanJSONObject(dec, findings, path, canaries)
		case '[':
			for i := 0; dec.More(); i++ {
				elem, err := dec.Token()
				if err != nil {
					return err
				}
				if err := scanJSONToken(dec, findings, fmt.Sprintf("%s[%d]", path, i), elem, canaries); err != nil {
					return err
				}
			}
			end, err := dec.Token()
			if err != nil {
				return err
			}
			if end != json.Delim(']') {
				return fmt.Errorf("expected ], got %v", end)
			}
			return nil
		default:
			return fmt.Errorf("unexpected delimiter %v", x)
		}
	case string:
		scanText(findings, "log.attr", fmt.Sprintf("log field %q", path), x, canaries)
	case json.Number:
		scanText(findings, "log.attr", fmt.Sprintf("log field %q", path), x.String(), canaries)
	case bool:
		scanText(findings, "log.attr", fmt.Sprintf("log field %q", path), strconv.FormatBool(x), canaries)
	case nil:
	default:
		scanText(findings, "log.attr", fmt.Sprintf("log field %q", path), fmt.Sprint(x), canaries)
	}
	return nil
}

// scanJSONLine streams a single JSON object line with json.Decoder.Token so
// duplicate keys (such as slog.With followed by the same key on the call) are
// all inspected rather than collapsed into a map.
func scanJSONLine(line string, canaries []string) ([]CanaryFinding, bool) {
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var lineFindings []CanaryFinding
	if err := scanJSONObject(dec, &lineFindings, "", canaries); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return lineFindings, true
}

// CheckLogOutput inspects JSON-lines (or plain text) log output for canary
// leaks across messages, top-level attributes and nested groups, including
// duplicate keys in a JSON object. Empty log output is reported as a finding
// so a discarded logger cannot pass vacuously.
func CheckLogOutput(raw string, canaries []string) []CanaryFinding {
	findings := validateCanaries(canaries)
	if len(findings) > 0 {
		return findings
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []CanaryFinding{{Surface: "log.empty", Detail: "no log output recorded"}}
	}
	for i, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if lineFindings, ok := scanJSONLine(line, canaries); ok {
			findings = append(findings, lineFindings...)
			continue
		}
		scanText(&findings, "log.raw", fmt.Sprintf("log line %d", i+1), line, canaries)
	}
	return findings
}

func scanAttrSet(findings *[]CanaryFinding, surface, metricName string, set attribute.Set, canaries []string) {
	for _, kv := range set.ToSlice() {
		key := string(kv.Key)
		scanText(findings, surface, fmt.Sprintf("metric %q attribute key", metricName), key, canaries)
		for _, v := range attrValues(kv.Value) {
			scanText(findings, surface, fmt.Sprintf("metric %q attribute %q", metricName, key), v, canaries)
		}
	}
}

func formatFloat(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) >= 1e18 {
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func scanMetricInt(findings *[]CanaryFinding, metricName, field string, v int64, canaries []string) {
	scanText(findings, "metric.value", fmt.Sprintf("metric %q %s", metricName, field), strconv.FormatInt(v, 10), canaries)
}

func scanMetricFloat(findings *[]CanaryFinding, metricName, field string, v float64, canaries []string) {
	scanText(findings, "metric.value", fmt.Sprintf("metric %q %s", metricName, field), formatFloat(v), canaries)
}

func scanExemplarAttrs(findings *[]CanaryFinding, metricName string, kvs []attribute.KeyValue, canaries []string) {
	for _, kv := range kvs {
		key := string(kv.Key)
		scanText(findings, "metric.attr", fmt.Sprintf("metric %q exemplar attribute key", metricName), key, canaries)
		for _, v := range attrValues(kv.Value) {
			scanText(findings, "metric.attr", fmt.Sprintf("metric %q exemplar attribute %q", metricName, key), v, canaries)
		}
	}
}

func scanExemplarsInt(findings *[]CanaryFinding, metricName string, exemplars []metricdata.Exemplar[int64], canaries []string) {
	for _, ex := range exemplars {
		scanMetricInt(findings, metricName, "exemplar", ex.Value, canaries)
		scanExemplarAttrs(findings, metricName, ex.FilteredAttributes, canaries)
	}
}

func scanExemplarsFloat(findings *[]CanaryFinding, metricName string, exemplars []metricdata.Exemplar[float64], canaries []string) {
	for _, ex := range exemplars {
		scanMetricFloat(findings, metricName, "exemplar", ex.Value, canaries)
		scanExemplarAttrs(findings, metricName, ex.FilteredAttributes, canaries)
	}
}

// CheckMetrics inspects collected OpenTelemetry metrics (resource, metric names,
// every data point's attribute set, numeric measurements and exemplars) for
// canary leaks. Empty metrics are reported as a finding.
func CheckMetrics(rm *metricdata.ResourceMetrics, canaries []string) []CanaryFinding {
	findings := validateCanaries(canaries)
	if len(findings) > 0 {
		return findings
	}
	if rm == nil {
		return []CanaryFinding{{Surface: "metric.empty", Detail: "no metrics collected"}}
	}
	if rm.Resource != nil {
		for _, kv := range rm.Resource.Attributes() {
			key := string(kv.Key)
			scanText(&findings, "metric.resource", "metric resource key", key, canaries)
			for _, v := range attrValues(kv.Value) {
				scanText(&findings, "metric.resource", fmt.Sprintf("metric resource %q", key), v, canaries)
			}
		}
	}
	var points int
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			scanText(&findings, "metric.name", "metric name", mt.Name, canaries)
			scanText(&findings, "metric.name", fmt.Sprintf("metric %q description", mt.Name), mt.Description, canaries)
			switch d := mt.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricInt(&findings, mt.Name, "value", dp.Value, canaries)
					scanExemplarsInt(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.Gauge[float64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricFloat(&findings, mt.Name, "value", dp.Value, canaries)
					scanExemplarsFloat(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricInt(&findings, mt.Name, "value", dp.Value, canaries)
					scanExemplarsInt(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.Sum[float64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricFloat(&findings, mt.Name, "value", dp.Value, canaries)
					scanExemplarsFloat(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.Histogram[int64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricInt(&findings, mt.Name, "sum", dp.Sum, canaries)
					if v, ok := dp.Min.Value(); ok {
						scanMetricInt(&findings, mt.Name, "min", v, canaries)
					}
					if v, ok := dp.Max.Value(); ok {
						scanMetricInt(&findings, mt.Name, "max", v, canaries)
					}
					scanExemplarsInt(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricFloat(&findings, mt.Name, "sum", dp.Sum, canaries)
					if v, ok := dp.Min.Value(); ok {
						scanMetricFloat(&findings, mt.Name, "min", v, canaries)
					}
					if v, ok := dp.Max.Value(); ok {
						scanMetricFloat(&findings, mt.Name, "max", v, canaries)
					}
					scanExemplarsFloat(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.ExponentialHistogram[int64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricInt(&findings, mt.Name, "sum", dp.Sum, canaries)
					if v, ok := dp.Min.Value(); ok {
						scanMetricInt(&findings, mt.Name, "min", v, canaries)
					}
					if v, ok := dp.Max.Value(); ok {
						scanMetricInt(&findings, mt.Name, "max", v, canaries)
					}
					scanExemplarsInt(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.ExponentialHistogram[float64]:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricFloat(&findings, mt.Name, "sum", dp.Sum, canaries)
					if v, ok := dp.Min.Value(); ok {
						scanMetricFloat(&findings, mt.Name, "min", v, canaries)
					}
					if v, ok := dp.Max.Value(); ok {
						scanMetricFloat(&findings, mt.Name, "max", v, canaries)
					}
					scanExemplarsFloat(&findings, mt.Name, dp.Exemplars, canaries)
				}
			case metricdata.Summary:
				for _, dp := range d.DataPoints {
					points++
					scanAttrSet(&findings, "metric.attr", mt.Name, dp.Attributes, canaries)
					scanMetricFloat(&findings, mt.Name, "sum", dp.Sum, canaries)
					for _, qv := range dp.QuantileValues {
						scanMetricFloat(&findings, mt.Name, "quantile", qv.Value, canaries)
					}
				}
			default:
				if d != nil {
					points++
					scanText(&findings, "metric.attr", fmt.Sprintf("metric %q data", mt.Name), fmt.Sprintf("%#v", d), canaries)
				}
			}
		}
	}
	if points == 0 {
		findings = append(findings, CanaryFinding{Surface: "metric.empty", Detail: "no metric data points collected"})
	}
	return findings
}

func pbValues(v *commonpb.AnyValue) []string {
	if v == nil {
		return nil
	}
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return []string{x.StringValue}
	case *commonpb.AnyValue_IntValue:
		return []string{strconv.FormatInt(x.IntValue, 10)}
	case *commonpb.AnyValue_DoubleValue:
		return []string{formatFloat(x.DoubleValue)}
	case *commonpb.AnyValue_BoolValue:
		return []string{strconv.FormatBool(x.BoolValue)}
	case *commonpb.AnyValue_BytesValue:
		return []string{string(x.BytesValue)}
	case *commonpb.AnyValue_ArrayValue:
		var out []string
		for _, elem := range x.ArrayValue.GetValues() {
			out = append(out, pbValues(elem)...)
		}
		return out
	case *commonpb.AnyValue_KvlistValue:
		var out []string
		for _, kv := range x.KvlistValue.GetValues() {
			out = append(out, kv.GetKey())
			out = append(out, pbValues(kv.GetValue())...)
		}
		return out
	default:
		return []string{fmt.Sprint(v)}
	}
}

func scanPBAttrs(findings *[]CanaryFinding, surface, location string, kvs []*commonpb.KeyValue, canaries []string) {
	for _, kv := range kvs {
		key := kv.GetKey()
		scanText(findings, surface, fmt.Sprintf("%s key", location), key, canaries)
		for _, v := range pbValues(kv.GetValue()) {
			scanText(findings, surface, fmt.Sprintf("%s attribute %q", location, key), v, canaries)
		}
	}
}

func scanPBNumberPoint(findings *[]CanaryFinding, metricName string, p *metricspb.NumberDataPoint, canaries []string) {
	scanPBAttrs(findings, "metric.attr", fmt.Sprintf("metric %q", metricName), p.GetAttributes(), canaries)
	switch v := p.GetValue().(type) {
	case *metricspb.NumberDataPoint_AsInt:
		scanMetricInt(findings, metricName, "value", v.AsInt, canaries)
	case *metricspb.NumberDataPoint_AsDouble:
		scanMetricFloat(findings, metricName, "value", v.AsDouble, canaries)
	}
	scanPBExemplars(findings, metricName, p.GetExemplars(), canaries)
}

func scanPBExemplars(findings *[]CanaryFinding, metricName string, exemplars []*metricspb.Exemplar, canaries []string) {
	for _, ex := range exemplars {
		scanPBAttrs(findings, "metric.attr", fmt.Sprintf("metric %q exemplar", metricName), ex.GetFilteredAttributes(), canaries)
		switch v := ex.GetValue().(type) {
		case *metricspb.Exemplar_AsInt:
			scanMetricInt(findings, metricName, "exemplar", v.AsInt, canaries)
		case *metricspb.Exemplar_AsDouble:
			scanMetricFloat(findings, metricName, "exemplar", v.AsDouble, canaries)
		}
	}
}

// CheckSink inspects every OTLP export request received by sink: decoded
// traces (including events, links, status, attributes, resource and scope),
// decoded logs, decoded metrics, and the raw OTLP wire bytes.
func CheckSink(sink *Sink, canaries []string, opts ...SinkCheckOption) []CanaryFinding {
	cfg := sinkCheckConfig{span: spanCheckConfig{checkAllowList: true}}
	for _, o := range opts {
		o(&cfg)
	}
	findings := validateCanaries(canaries)
	if len(findings) > 0 {
		return findings
	}
	if sink == nil {
		return []CanaryFinding{{Surface: "otlp.empty", Detail: "nil sink"}}
	}
	reqs := sink.Requests()
	if len(reqs) == 0 {
		return []CanaryFinding{{Surface: "otlp.empty", Detail: "no OTLP exports received"}}
	}

	var spanCount, logCount, metricPointCount int
	for _, r := range reqs {
		scanText(&findings, "otlp.raw", fmt.Sprintf("export path %s", r.Path), r.Path, canaries)
		if len(r.Body) > 0 {
			scanText(&findings, "otlp.raw", fmt.Sprintf("raw export body %s", r.Path), string(r.Body), canaries)
		}
		switch {
		case strings.HasSuffix(r.Path, "/v1/traces"):
			var req coltrace.ExportTraceServiceRequest
			if err := proto.Unmarshal(r.Body, &req); err != nil {
				findings = append(findings, CanaryFinding{Surface: "otlp.decode", Detail: fmt.Sprintf("decode %s: %v", r.Path, err)})
				continue
			}
			for _, rs := range req.ResourceSpans {
				scanPBAttrs(&findings, "span.resource", "trace resource", rs.GetResource().GetAttributes(), canaries)
				for _, ss := range rs.ScopeSpans {
					if sc := ss.GetScope(); sc != nil {
						scanText(&findings, "span.scope", "trace scope name", sc.GetName(), canaries)
						scanText(&findings, "span.scope", "trace scope version", sc.GetVersion(), canaries)
						scanPBAttrs(&findings, "span.scope", "trace scope", sc.GetAttributes(), canaries)
					}
					for _, sp := range ss.Spans {
						spanCount++
						scanText(&findings, "span.name", "span name", sp.GetName(), canaries)
						scanText(&findings, "span.status", fmt.Sprintf("span %q status", sp.GetName()), sp.GetStatus().GetMessage(), canaries)
						for _, kv := range sp.GetAttributes() {
							key := kv.GetKey()
							vals := pbValues(kv.GetValue())
							checkSpanAttrKey(&findings, sp.GetName(), key, vals, cfg.span.checkAllowList)
							scanText(&findings, "span.attr_key", fmt.Sprintf("span %q attribute key", sp.GetName()), key, canaries)
							for _, v := range vals {
								scanText(&findings, "span.attr", fmt.Sprintf("span %q attribute %q", sp.GetName(), key), v, canaries)
							}
						}
						for _, ev := range sp.GetEvents() {
							scanText(&findings, "span.event", fmt.Sprintf("span %q event name", sp.GetName()), ev.GetName(), canaries)
							scanPBAttrs(&findings, "span.event", fmt.Sprintf("span %q event %q", sp.GetName(), ev.GetName()), ev.GetAttributes(), canaries)
						}
						for _, l := range sp.GetLinks() {
							for _, kv := range l.GetAttributes() {
								key := kv.GetKey()
								vals := pbValues(kv.GetValue())
								checkSpanAttrKey(&findings, sp.GetName(), key, vals, cfg.span.checkAllowList)
								scanText(&findings, "span.link", fmt.Sprintf("span %q link attribute key", sp.GetName()), key, canaries)
								for _, v := range vals {
									scanText(&findings, "span.link", fmt.Sprintf("span %q link attribute %q", sp.GetName(), key), v, canaries)
								}
							}
						}
					}
				}
			}
		case strings.HasSuffix(r.Path, "/v1/logs"):
			var req collogs.ExportLogsServiceRequest
			if err := proto.Unmarshal(r.Body, &req); err != nil {
				findings = append(findings, CanaryFinding{Surface: "otlp.decode", Detail: fmt.Sprintf("decode %s: %v", r.Path, err)})
				continue
			}
			for _, rl := range req.ResourceLogs {
				scanPBAttrs(&findings, "log.resource", "log resource", rl.GetResource().GetAttributes(), canaries)
				for _, sl := range rl.ScopeLogs {
					if sc := sl.GetScope(); sc != nil {
						scanText(&findings, "log.scope", "log scope name", sc.GetName(), canaries)
						scanPBAttrs(&findings, "log.scope", "log scope", sc.GetAttributes(), canaries)
					}
					for _, lr := range sl.LogRecords {
						logCount++
						for _, v := range pbValues(lr.GetBody()) {
							scanText(&findings, "log.body", "OTLP log body", v, canaries)
						}
						scanPBAttrs(&findings, "log.attr", "OTLP log", lr.GetAttributes(), canaries)
					}
				}
			}
		case strings.HasSuffix(r.Path, "/v1/metrics"):
			var req colmetrics.ExportMetricsServiceRequest
			if err := proto.Unmarshal(r.Body, &req); err != nil {
				findings = append(findings, CanaryFinding{Surface: "otlp.decode", Detail: fmt.Sprintf("decode %s: %v", r.Path, err)})
				continue
			}
			for _, rm := range req.ResourceMetrics {
				scanPBAttrs(&findings, "metric.resource", "metric resource", rm.GetResource().GetAttributes(), canaries)
				for _, sm := range rm.ScopeMetrics {
					for _, m := range sm.Metrics {
						scanText(&findings, "metric.name", "metric name", m.GetName(), canaries)
						scanText(&findings, "metric.name", fmt.Sprintf("metric %q description", m.GetName()), m.GetDescription(), canaries)
						if g := m.GetGauge(); g != nil {
							for _, p := range g.DataPoints {
								metricPointCount++
								scanPBNumberPoint(&findings, m.GetName(), p, canaries)
							}
						}
						if su := m.GetSum(); su != nil {
							for _, p := range su.DataPoints {
								metricPointCount++
								scanPBNumberPoint(&findings, m.GetName(), p, canaries)
							}
						}
						if h := m.GetHistogram(); h != nil {
							for _, p := range h.DataPoints {
								metricPointCount++
								scanPBAttrs(&findings, "metric.attr", fmt.Sprintf("metric %q", m.GetName()), p.GetAttributes(), canaries)
								if p.Sum != nil {
									scanMetricFloat(&findings, m.GetName(), "sum", *p.Sum, canaries)
								}
								if p.Min != nil {
									scanMetricFloat(&findings, m.GetName(), "min", *p.Min, canaries)
								}
								if p.Max != nil {
									scanMetricFloat(&findings, m.GetName(), "max", *p.Max, canaries)
								}
								scanPBExemplars(&findings, m.GetName(), p.GetExemplars(), canaries)
							}
						}
						if eh := m.GetExponentialHistogram(); eh != nil {
							for _, p := range eh.DataPoints {
								metricPointCount++
								scanPBAttrs(&findings, "metric.attr", fmt.Sprintf("metric %q", m.GetName()), p.GetAttributes(), canaries)
								if p.Sum != nil {
									scanMetricFloat(&findings, m.GetName(), "sum", *p.Sum, canaries)
								}
								if p.Min != nil {
									scanMetricFloat(&findings, m.GetName(), "min", *p.Min, canaries)
								}
								if p.Max != nil {
									scanMetricFloat(&findings, m.GetName(), "max", *p.Max, canaries)
								}
								scanPBExemplars(&findings, m.GetName(), p.GetExemplars(), canaries)
							}
						}
						if sy := m.GetSummary(); sy != nil {
							for _, p := range sy.DataPoints {
								metricPointCount++
								scanPBAttrs(&findings, "metric.attr", fmt.Sprintf("metric %q", m.GetName()), p.GetAttributes(), canaries)
								scanMetricFloat(&findings, m.GetName(), "sum", p.GetSum(), canaries)
								for _, qv := range p.GetQuantileValues() {
									scanMetricFloat(&findings, m.GetName(), "quantile", qv.GetValue(), canaries)
								}
							}
						}
					}
				}
			}
		}
	}
	if cfg.requireSpans && spanCount == 0 {
		findings = append(findings, CanaryFinding{Surface: "span.empty", Detail: "no OTLP spans received"})
	}
	if cfg.requireLogs && logCount == 0 {
		findings = append(findings, CanaryFinding{Surface: "log.empty", Detail: "no OTLP log records received"})
	}
	if cfg.requireMetrics && metricPointCount == 0 {
		findings = append(findings, CanaryFinding{Surface: "metric.empty", Detail: "no OTLP metric points received"})
	}
	return findings
}
