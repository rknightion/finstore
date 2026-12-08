package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/rknightion/finstore/internal/semconv"
	"github.com/rknightion/finstore/internal/telemetry"
	"github.com/rknightion/finstore/internal/telemetry/telemetrytest"
)

func assertWebCaught(t *testing.T, findings []telemetrytest.CanaryFinding, wantSurface, wantNeedle string) {
	t.Helper()
	for _, f := range findings {
		if f.Surface == wantSurface && (wantNeedle == "" || strings.Contains(f.Detail, wantNeedle)) {
			return
		}
	}
	t.Fatalf("seeded web privacy fault not caught: want surface %q mentioning %q, got findings %v", wantSurface, wantNeedle, findings)
}

// Self-sabotage gate for web OAuth callbacks, signed-in identity headers and financial PII:
// exercises the real web.Server + telemetry.HTTPHandler pipeline and the exact checkWebCanaries
// function called by TestACallbackWithCanaryCodeAndStateLeaksNothing,
// TestAFailedExchangeWithCanaryValuesLeaksNothing and TestTheSignedInAddressLeaksNothing.
func TestWebPrivacyCanarySelfSabotage(t *testing.T) {
	const (
		codeFragment  = "7c2x"
		stateFragment = "91ay"
		canaryCode    = "CANARYCODE-" + codeFragment + "/+=1"
		canaryState   = "CANARYSTATE-" + stateFragment
		canaryReferer = "CANARYREFERER-4w6y"
		canaryBearer  = "CANARYBEARER-2k7t"
		canaryCookie  = "CANARYCOOKIE-8q3z"
		canaryEmail   = "canary-ident-8e3z@canary-domain.invalid"
		canaryAcctNo  = "84920173"
		canarySort    = "10-20-30"
		canaryIBAN    = "GB00TEST10203084920173"
		canaryBalance = "98765.43"
		canaryDesc    = "SYNTHETIC-TXN-DESC-9x7q"
		canaryPayee   = "SYNTHETIC-PAYEE-CORP-4k2m"
	)
	canaries := []string{
		codeFragment, stateFragment, canaryCode, canaryState,
		canaryReferer, canaryBearer, canaryCookie, canaryEmail,
		canaryAcctNo, canarySort, canaryIBAN, canaryBalance, canaryDesc, canaryPayee,
	}

	withSaboteur := func(t *testing.T, inject func(w http.ResponseWriter, r *http.Request, tr *traced)) *traced {
		t.Helper()
		tr := newTraced(t, canaryEmail)
		tr.three.attempt(canaryState, srcLloyds)
		inner := tr.three.h
		sabotaged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inner.ServeHTTP(w, r)
			if inject != nil {
				inject(w, r, tr)
			}
		})
		tr.h = telemetry.HTTPHandler(sabotaged, tr.providers)
		return tr
	}

	callbackTarget := "/callback/monzo?code=" + url.QueryEscape(canaryCode) + "&state=" + canaryState
	callbackHeaders := map[string]string{
		"Referer":       "https://auth.bank.test/?code=" + canaryReferer,
		"Authorization": "Bearer " + canaryBearer,
		"Cookie":        "session=" + canaryCookie,
	}

	// Clean control passes checkWebCanaries with zero findings.
	t.Run("clean callback control passes", func(t *testing.T) {
		tr := withSaboteur(t, nil)
		if rec := tr.do(http.MethodGet, callbackTarget, callbackHeaders); rec.Code != http.StatusSeeOther {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		telemetrytest.AssertNoCanaryLeaks(t, checkWebCanaries(t, tr, canaries, true, true))
	})

	cases := []struct {
		name        string
		method      string
		target      string
		headers     map[string]string
		wantStatus  int
		setup       func(tr *traced)
		inject      func(w http.ResponseWriter, r *http.Request, tr *traced)
		wantSurface string
		wantNeedle  string
	}{
		{
			name:       "otelhttp 0.73.0 url.query leaking url-encoded oauth code and state (#244)",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("url.query", r.URL.RawQuery))
			},
			wantSurface: "span.attr",
			wantNeedle:  canaryCode,
		},
		{
			name:       "shared truelayer callback url.query leaking oauth state (#244)",
			method:     http.MethodGet,
			target:     "/callback/truelayer?code=" + url.QueryEscape(canaryCode) + "&state=" + canaryState,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("url.query", r.URL.RawQuery))
			},
			wantSurface: "span.attr",
			wantNeedle:  canaryState,
		},
		{
			name:       "url.full leaking oauth query string",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.String(semconv.SpanURLFull, "https://finstore.example.test"+r.URL.RequestURI()))
			},
			wantSurface: "span.attr",
			wantNeedle:  canaryState,
		},
		{
			name:       "span name leaking oauth callback query",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				r.Pattern = "GET " + r.URL.RequestURI()
			},
			wantSurface: "span.name",
			wantNeedle:  canaryCode,
		},
		{
			name:       "authorization bearer header leaked on server span",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.StringSlice("http.request.header.authorization", r.Header.Values("Authorization")))
			},
			wantSurface: "span.attr",
			wantNeedle:  canaryBearer,
		},
		{
			name:       "cookie header leaked on server span",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.StringSlice("http.request.header.cookie", r.Header.Values("Cookie")))
			},
			wantSurface: "span.attr",
			wantNeedle:  canaryCookie,
		},
		{
			name:       "referer header leaked on server span",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.StringSlice("http.request.header.referer", r.Header.Values("Referer")))
			},
			wantSurface: "span.attr",
			wantNeedle:  canaryReferer,
		},
		{
			name:       "signed-in identity header leaked on connect span",
			method:     http.MethodPost,
			target:     "/connect/monzo",
			headers:    map[string]string{authHeader: canaryEmail, "Sec-Fetch-Site": "same-origin"},
			wantStatus: http.StatusOK,
			inject: func(_ http.ResponseWriter, r *http.Request, _ *traced) {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.StringSlice("http.request.header.x-auth-request-email", r.Header.Values(authHeader)))
			},
			wantSurface: "span.attr",
			wantNeedle:  canaryEmail,
		},
		{
			name:       "connector callback span status quoting financial PII",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			setup: func(tr *traced) {
				tr.three.monzo.onCallback = func(ctx context.Context) {
					trace.SpanFromContext(ctx).SetStatus(codes.Error, "bank rejected "+canaryIBAN+" "+canarySort)
				}
			},
			wantSurface: "span.status",
			wantNeedle:  canaryIBAN,
		},
		{
			name:       "connector callback span event quoting balance and payee",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			setup: func(tr *traced) {
				tr.three.monzo.onCallback = func(ctx context.Context) {
					trace.SpanFromContext(ctx).RecordError(errors.New("acct " + canaryAcctNo + " bal " + canaryBalance + " payee " + canaryPayee))
				}
			},
			wantSurface: "span.event",
			wantNeedle:  canaryPayee,
		},
		{
			name:       "web log body leaking oauth callback query",
			method:     http.MethodGet,
			target:     callbackTarget,
			headers:    callbackHeaders,
			wantStatus: http.StatusSeeOther,
			inject: func(_ http.ResponseWriter, r *http.Request, tr *traced) {
				tr.logs.WriteString(`{"level":"INFO","msg":"callback ` + r.URL.RequestURI() + `"}` + "\n")
			},
			wantSurface: "log.body",
			wantNeedle:  canaryState,
		},
		{
			name:       "web log endpoint attribute leaking transaction description",
			method:     http.MethodGet,
			target:     "/",
			headers:    map[string]string{authHeader: canaryEmail},
			wantStatus: http.StatusOK,
			inject: func(_ http.ResponseWriter, _ *http.Request, tr *traced) {
				tr.logs.WriteString(`{"level":"INFO","msg":"status","endpoint":"/","account":"` + canaryDesc + `"}` + "\n")
			},
			wantSurface: "log.attr",
			wantNeedle:  canaryDesc,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := withSaboteur(t, tc.inject)
			if tc.setup != nil {
				tc.setup(tr)
			}
			if rec := tr.do(tc.method, tc.target, tc.headers); rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			findings := checkWebCanaries(t, tr, canaries, true, true)
			assertWebCaught(t, findings, tc.wantSurface, tc.wantNeedle)
		})
	}

	t.Run("empty spans fails gate instead of passing vacuously", func(t *testing.T) {
		tr := withSaboteur(t, nil)
		if rec := tr.do(http.MethodGet, callbackTarget, callbackHeaders); rec.Code != http.StatusSeeOther {
			t.Fatalf("status %d", rec.Code)
		}
		tr.mem.Reset()
		assertWebCaught(t, checkWebCanaries(t, tr, canaries, true, true), "span.empty", "")
	})

	t.Run("empty logs fails gate instead of passing vacuously", func(t *testing.T) {
		tr := withSaboteur(t, nil)
		if rec := tr.do(http.MethodGet, callbackTarget, callbackHeaders); rec.Code != http.StatusSeeOther {
			t.Fatalf("status %d", rec.Code)
		}
		tr.logs.Reset()
		assertWebCaught(t, checkWebCanaries(t, tr, canaries, true, true), "log.empty", "")
	})
}
