package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rknightion/finstore/internal/consent"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/telemetry"
)

const (
	allowedEmail = "owner@example.com"
	authHeader   = "X-Auth-Request-Email"
)

var errRefused = errors.New("refused")

type fakeConn struct {
	// url is the bank login URL AuthoriseURL returns; empty means the default.
	url            string
	authoriseCalls int
	authoriseErr   error
	callbackCalls  int
	callbackErr    error
	gotState       string
	gotCode        string
	syncCalls      int
	// onCallback, when set, runs inside HandleCallback with its context.
	onCallback func(ctx context.Context)
	// onSync, when set, runs inside Sync with its context.
	onSync func(ctx context.Context)
}

func (f *fakeConn) Sync(ctx context.Context) bool {
	f.syncCalls++
	if f.onSync != nil {
		f.onSync(ctx)
	}
	return true
}

func (f *fakeConn) AuthoriseURL(context.Context) (string, error) {
	f.authoriseCalls++
	if f.url != "" {
		return f.url, f.authoriseErr
	}
	return "https://auth.bank.test/?client_id=c&state=s", f.authoriseErr
}

func (f *fakeConn) HandleCallback(ctx context.Context, state, code string) error {
	f.callbackCalls++
	f.gotState, f.gotCode = state, code
	if f.onCallback != nil {
		f.onCallback(ctx)
	}
	return f.callbackErr
}

type fakeReader struct {
	pingErr     error
	sources     []store.SyncStatusRow
	coverage    []store.CoverageRow
	readErr     error
	coverageErr error
	// attempts maps a state's SHA-256 (as a string) to its source; a state not in it is unusable.
	attempts     map[string]string
	attemptErr   error
	attemptCalls int
}

func (f *fakeReader) ConnectAttemptSource(_ context.Context, stateSHA256 []byte, _ time.Time) (string, error) {
	f.attemptCalls++
	if f.attemptErr != nil {
		return "", f.attemptErr
	}
	src, ok := f.attempts[string(stateSHA256)]
	if !ok {
		return "", store.ErrAttemptUnusable
	}
	return src, nil
}

func (f *fakeReader) Ping(context.Context) error { return f.pingErr }

func (f *fakeReader) SyncStatus(context.Context) ([]store.SyncStatusRow, error) {
	return f.sources, f.readErr
}

func (f *fakeReader) Coverage(context.Context) ([]store.CoverageRow, error) {
	if f.coverageErr != nil {
		return nil, f.coverageErr
	}
	return f.coverage, f.readErr
}

func newServer(t *testing.T, conn *fakeConn, read *fakeReader, logTo io.Writer) http.Handler {
	t.Helper()
	if logTo == nil {
		logTo = io.Discard
	}
	s, err := New(options(logTo, monzoSource(conn)), read)
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler()
}

func options(logTo io.Writer, sources ...Source) Options {
	return Options{
		AllowedEmails: []string{allowedEmail},
		AuthHeader:    authHeader,
		Sources:       sources,
		Location:      time.UTC,
		Now:           func() time.Time { return time.Date(2030, 3, 4, 5, 6, 0, 0, time.UTC) },
		Log:           telemetry.NewLogger(logTo, slog.LevelDebug),
	}
}

func monzoSource(conn *fakeConn) Source {
	return Source{
		Name: "monzo", Label: "Monzo", ConnectPath: "/connect/monzo", SyncPath: "/sync/monzo",
		CallbackPath: "/callback/monzo", AuthURL: "https://auth.bank.test/", Connector: conn,
		Sync:      conn.Sync,
		IsRefusal: func(err error) bool { return errors.Is(err, errRefused) },
	}
}

const (
	srcLloyds  = "truelayer:ob-lloyds"
	srcTLMonzo = "truelayer:ob-monzo"
)

// threeSources is Monzo and both TrueLayer connections, the two sharing one callback.
type threeSources struct {
	monzo, lloyds, tlMonzo *fakeConn
	read                   *fakeReader
	h                      http.Handler
}

func newThree(t *testing.T, logTo io.Writer) *threeSources {
	t.Helper()
	if logTo == nil {
		logTo = io.Discard
	}
	ts := &threeSources{
		monzo:   &fakeConn{},
		lloyds:  &fakeConn{url: "https://auth.truelayer.test/?provider_id=ob-lloyds&state=s"},
		tlMonzo: &fakeConn{url: "https://auth.truelayer.test/?provider_id=ob-monzo&state=s"},
		read:    &fakeReader{attempts: map[string]string{}},
	}
	tl := func(name, label string, conn *fakeConn) Source {
		return Source{
			Name: name, Label: label,
			ConnectPath:  "/connect/" + strings.ReplaceAll(name, ":", "/"),
			SyncPath:     "/sync/" + strings.ReplaceAll(name, ":", "/"),
			CallbackPath: "/callback/truelayer", AuthURL: "https://auth.truelayer.test", Connector: conn,
			Sync:      conn.Sync,
			IsRefusal: func(err error) bool { return errors.Is(err, errRefused) },
		}
	}
	s, err := New(options(logTo, monzoSource(ts.monzo),
		tl(srcLloyds, "Lloyds (TrueLayer)", ts.lloyds), tl(srcTLMonzo, "Monzo (TrueLayer)", ts.tlMonzo)), ts.read)
	if err != nil {
		t.Fatal(err)
	}
	ts.h = s.Handler()
	return ts
}

// attempt registers a live attempt for source and returns its state.
func (ts *threeSources) attempt(state, source string) string {
	ts.read.attempts[string(consent.HashState(state))] = source
	return state
}

func (ts *threeSources) callbackCalls() int {
	return ts.monzo.callbackCalls + ts.lloyds.callbackCalls + ts.tlMonzo.callbackCalls
}

func do(h http.Handler, method, target string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func signedIn(extra map[string]string) map[string]string {
	h := map[string]string{authHeader: allowedEmail}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

// The proxy in front turns 401 and 403 into a login redirect, so anything but 404 here would loop
// a signed-in user who is not on the list.
func TestPagesAnswer404ToAnyoneNotOnTheAllowList(t *testing.T) {
	cases := map[string]map[string]string{
		"no header":       {},
		"other address":   {authHeader: "someone@example.com"},
		"empty":           {authHeader: ""},
		"prefix of entry": {authHeader: allowedEmail[:len(allowedEmail)-1]},
		"entry as suffix": {authHeader: "x" + allowedEmail},
		"list of two":     {authHeader: allowedEmail + ",someone@example.com"},
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			conn := &fakeConn{}
			h := newServer(t, conn, &fakeReader{}, nil)
			if rec := do(h, http.MethodGet, "/", header); rec.Code != http.StatusNotFound {
				t.Errorf("GET / = %d, want 404", rec.Code)
			}
			post := map[string]string{"Sec-Fetch-Site": "same-origin"}
			for k, v := range header {
				post[k] = v
			}
			if rec := do(h, http.MethodPost, "/connect/monzo", post); rec.Code != http.StatusNotFound {
				t.Errorf("POST /connect/monzo = %d, want 404", rec.Code)
			}
			if rec := do(h, http.MethodPost, "/sync/monzo", post); rec.Code != http.StatusNotFound {
				t.Errorf("POST /sync/monzo = %d, want 404", rec.Code)
			}
			if conn.authoriseCalls != 0 || conn.syncCalls != 0 {
				t.Errorf("a connect or sync ran for a caller not on the allow-list")
			}
		})
	}
}

func TestAllowListIgnoresCaseAndSpacing(t *testing.T) {
	h := newServer(t, &fakeConn{}, &fakeReader{}, nil)
	rec := do(h, http.MethodGet, "/", map[string]string{authHeader: " Owner@Example.com "})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
}

// Two header lines could come from a client that sends its own copy alongside the proxy's.
func TestTwoAuthHeaderLinesAreRefused(t *testing.T) {
	h := newServer(t, &fakeConn{}, &fakeReader{}, nil)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Add(authHeader, allowedEmail)
	req.Header.Add(authHeader, "someone@example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET / = %d, want 404", rec.Code)
	}
}

func TestAnEmptyAllowListIsRefusedAtStart(t *testing.T) {
	if _, err := New(Options{AuthHeader: authHeader, Sources: []Source{monzoSource(&fakeConn{})}}, &fakeReader{}); err == nil {
		t.Fatal("New accepted an empty allow-list")
	}
}

func TestHealthzNeedsNoSignInAndReflectsTheDatabase(t *testing.T) {
	read := &fakeReader{}
	h := newServer(t, &fakeConn{}, read, nil)
	rec := do(h, http.MethodGet, "/healthz", nil)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "ok" {
		t.Fatalf("healthy: %d %q", rec.Code, rec.Body.String())
	}
	read.pingErr = errors.New("connection refused to db.internal.test")
	rec = do(h, http.MethodGet, "/healthz", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unhealthy: %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "db.internal.test") {
		t.Fatalf("the health route leaked the database error: %q", rec.Body.String())
	}
}

func TestConnectRedirectsOnlyASameOriginPost(t *testing.T) {
	for _, site := range []string{"", "cross-site", "same-site", "none"} {
		conn := &fakeConn{}
		h := newServer(t, conn, &fakeReader{}, nil)
		rec := do(h, http.MethodPost, "/connect/monzo", signedIn(map[string]string{"Sec-Fetch-Site": site}))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("Sec-Fetch-Site %q: %d, want 400", site, rec.Code)
		}
		if conn.authoriseCalls != 0 {
			t.Errorf("Sec-Fetch-Site %q started a connect attempt", site)
		}
	}
	conn := &fakeConn{}
	h := newServer(t, conn, &fakeReader{}, nil)
	rec := do(h, http.MethodPost, "/connect/monzo", signedIn(map[string]string{"Sec-Fetch-Site": "same-origin"}))
	if got := continueTarget(t, rec); !strings.HasPrefix(got, "https://auth.bank.test/") {
		t.Fatalf("continue page leads to %q", got)
	}
	if conn.authoriseCalls != 1 {
		t.Fatalf("authorise calls = %d, want 1", conn.authoriseCalls)
	}
}

func TestConnectIsNotReachableByGet(t *testing.T) {
	conn := &fakeConn{}
	h := newServer(t, conn, &fakeReader{}, nil)
	rec := do(h, http.MethodGet, "/connect/monzo", signedIn(map[string]string{"Sec-Fetch-Site": "same-origin"}))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /connect/monzo = %d, want 405", rec.Code)
	}
	if conn.authoriseCalls != 0 {
		t.Fatal("a GET started a connect attempt")
	}
}

func TestCallbackNeedsNoSignInAndPassesStateAndCode(t *testing.T) {
	conn := &fakeConn{}
	h := newServer(t, conn, &fakeReader{}, nil)
	rec := do(h, http.MethodGet, "/callback/monzo?code=CODE-MARKER&state=STATE-MARKER", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("callback: %d to %q, want 303 to /", rec.Code, rec.Header().Get("Location"))
	}
	if conn.gotState != "STATE-MARKER" || conn.gotCode != "CODE-MARKER" {
		t.Fatalf("connector got state %q code %q", conn.gotState, conn.gotCode)
	}
}

func TestCallbackRefusalsAre400AndOtherFailuresAre502(t *testing.T) {
	conn := &fakeConn{callbackErr: errRefused}
	h := newServer(t, conn, &fakeReader{}, nil)
	if rec := do(h, http.MethodGet, "/callback/monzo?code=c&state=s", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("refused state: %d, want 400", rec.Code)
	}
	conn.callbackErr = errors.New("token exchange failed for CODE-MARKER")
	rec := do(h, http.MethodGet, "/callback/monzo?code=c&state=s", nil)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("other failure: %d, want 502", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "CODE-MARKER") {
		t.Errorf("the callback leaked an error's text: %q", rec.Body.String())
	}
}

func TestCallbackWithoutStateOrCodeNeverReachesTheConnector(t *testing.T) {
	for _, target := range []string{"/callback/monzo", "/callback/monzo?code=c", "/callback/monzo?state=s"} {
		conn := &fakeConn{}
		h := newServer(t, conn, &fakeReader{}, nil)
		if rec := do(h, http.MethodGet, target, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", target, rec.Code)
		}
		if conn.callbackCalls != 0 {
			t.Errorf("%s reached the connector", target)
		}
	}
}

// The callback URL carries the authorisation code and the state value; neither may reach a log.
func TestRequestLogCarriesTheRouteNameAndNeverTheURL(t *testing.T) {
	var buf bytes.Buffer
	conn := &fakeConn{callbackErr: errors.New("failure mentioning CODE-MARKER")}
	h := newServer(t, conn, &fakeReader{}, &buf)
	do(h, http.MethodGet, "/callback/monzo?code=CODE-MARKER&state=STATE-MARKER", nil)
	out := buf.String()
	if !strings.Contains(out, `"endpoint":"/callback/monzo"`) {
		t.Fatalf("no request line with the route name in: %s", out)
	}
	for _, marker := range []string{"CODE-MARKER", "STATE-MARKER"} {
		if strings.Contains(out, marker) {
			t.Fatalf("log contains %s: %s", marker, out)
		}
	}
}

func TestStatusPageShowsStatesDatesAndCountsButNoAmount(t *testing.T) {
	approved := time.Date(2030, 1, 2, 10, 0, 0, 0, time.UTC)
	imported := time.Date(2030, 2, 1, 9, 30, 0, 0, time.UTC)
	read := &fakeReader{
		sources: []store.SyncStatusRow{
			{
				Source: "monzo", ConsentState: new("awaiting_approval"), ApprovedAt: &approved,
				DaysToExpiry: new(41), LastRunOutcome: new("ok"),
			},
			{Source: "import", LastImportAt: map[string]*time.Time{"bank-joint": &imported}},
		},
		coverage: []store.CoverageRow{
			{
				AccountSlug: "bank-joint", Feed: "file", TransactionCount: 1234,
				EarliestDate:        new(time.Date(2029, 5, 1, 0, 0, 0, 0, time.UTC)),
				LatestDate:          new(time.Date(2030, 1, 31, 0, 0, 0, 0, time.UTC)),
				ReconciliationState: store.StateMismatch,
				LastDiffMinor:       new(int64(987654321)),
				Gaps: []store.Gap{{
					From: new(time.Date(2029, 8, 31, 0, 0, 0, 0, time.UTC)),
					To:   time.Date(2029, 10, 1, 0, 0, 0, 0, time.UTC), Reason: store.GapNoFile,
					DiffMinor: new(int64(555444333)),
				}},
			},
		},
	}
	h := newServer(t, &fakeConn{}, read, nil)
	rec := do(h, http.MethodGet, "/", signedIn(nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"awaiting approval", "2030-01-02 10:00", ">41<", "bank-joint", "1234", "2029-05-01", "2030-01-31",
		"mismatch", "2029-08-31 to 2029-10-01", store.GapNoFile, "2030-02-01 09:30", "Reconnect Monzo",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, amount := range []string{"987654321", "555444333"} {
		if strings.Contains(body, amount) {
			t.Errorf("page shows the amount %s", amount)
		}
	}
}

// A consent that has ended (lost or expired) has no expiry to look forward to: the page shows
// neither the date it was expected to end nor a count of days left, which for an expired one
// would be a negative number. An active consent shows both.
func TestStatusPageShowsNoExpiryDateOrDaysLeftForALostOrExpiredConsent(t *testing.T) {
	approved := time.Date(2030, 1, 2, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		state              string
		expiry             time.Time
		days               int
		wantDate, wantDays bool
	}{
		{state: store.ConsentActive, expiry: time.Date(2030, 4, 3, 11, 45, 0, 0, time.UTC), days: 41, wantDate: true, wantDays: true},
		{state: store.ConsentLost, expiry: time.Date(2030, 5, 17, 8, 15, 0, 0, time.UTC), days: 57},
		{state: store.ConsentExpired, expiry: time.Date(2030, 3, 9, 7, 5, 0, 0, time.UTC), days: -3},
	} {
		t.Run(tc.state, func(t *testing.T) {
			read := &fakeReader{sources: []store.SyncStatusRow{{
				Source: "monzo", ConsentState: new(tc.state), ApprovedAt: &approved,
				ExpectedExpiryAt: &tc.expiry, DaysToExpiry: new(tc.days), LastRunOutcome: new("ok"),
			}}}
			body := do(newServer(t, &fakeConn{}, read, nil), http.MethodGet, "/", signedIn(nil)).Body.String()
			if !strings.Contains(body, "2030-01-02 10:00") || !strings.Contains(body, tc.state) {
				t.Fatalf("page lacks the approval date or the state %q: %s", tc.state, body)
			}
			date := tc.expiry.Format("2006-01-02 15:04")
			if got := strings.Contains(body, date); got != tc.wantDate {
				t.Errorf("page shows the expiry date %q: %v, want %v", date, got, tc.wantDate)
			}
			days := fmt.Sprintf(">%d<", tc.days)
			if got := strings.Contains(body, days); got != tc.wantDays {
				t.Errorf("page shows the days left %q: %v, want %v", days, got, tc.wantDays)
			}
			// The rows are still there, with a dash, so the layout does not change with the state.
			if !tc.wantDate && !strings.Contains(body, "<dt>Expected to end</dt><dd>none</dd>") {
				t.Errorf("page does not show none for the expiry date: %s", body)
			}
			if !tc.wantDays && !strings.Contains(body, "<dt>Days left</dt><dd>none</dd>") {
				t.Errorf("page does not show none for the days left: %s", body)
			}
		})
	}
}

func TestStatusPageNamesWhereEachAccountsDataComesFrom(t *testing.T) {
	read := &fakeReader{coverage: []store.CoverageRow{
		{AccountSlug: "monzo-current", Feed: "api", Source: "monzo"},
		{AccountSlug: "lloyds-joint", Feed: "api", Source: "truelayer:ob-lloyds"},
		{AccountSlug: "bank-joint", Feed: "file", Source: "manual"},
	}}
	h := newServer(t, &fakeConn{}, read, nil)
	body := do(h, http.MethodGet, "/", signedIn(nil)).Body.String()
	for _, want := range []string{
		"<td>monzo-current</td><td>Monzo API</td>",
		"<td>lloyds-joint</td><td>TrueLayer</td>",
		"<td>bank-joint</td><td>statement file</td>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestStatusPageOffersConnectBeforeAnyConsentExists(t *testing.T) {
	h := newServer(t, &fakeConn{}, &fakeReader{}, nil)
	body := do(h, http.MethodGet, "/", signedIn(nil)).Body.String()
	if !strings.Contains(body, "Connect Monzo") || strings.Contains(body, "Reconnect Monzo") {
		t.Fatalf("page does not offer a first connection: %s", body)
	}
	if !strings.Contains(body, "not connected") {
		t.Fatalf("page does not say the source is not connected")
	}
}

func TestStatusPageAnswers503WhenTheDatabaseCannotBeRead(t *testing.T) {
	h := newServer(t, &fakeConn{}, &fakeReader{readErr: errors.New("relation missing at db.internal.test")}, nil)
	rec := do(h, http.MethodGet, "/", signedIn(nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET / = %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "db.internal.test") {
		t.Fatalf("page leaked the database error")
	}
}

// The style sheet is allowed by its hash, so a page whose inline style differs from the hashed
// text renders unstyled, and a policy without the bank's origin blocks the connect redirect.
func TestContentSecurityPolicyMatchesThePage(t *testing.T) {
	h := newServer(t, &fakeConn{}, &fakeReader{}, nil)
	rec := do(h, http.MethodGet, "/", signedIn(nil))
	csp := rec.Header().Get("Content-Security-Policy")
	body := rec.Body.String()
	start, end := strings.Index(body, "<style>"), strings.Index(body, "</style>")
	if start < 0 || end < 0 {
		t.Fatal("no style element")
	}
	sum := sha256.Sum256([]byte(body[start+len("<style>") : end]))
	want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if !strings.Contains(csp, want) {
		t.Fatalf("policy %q does not allow the page's style %s", csp, want)
	}
	for _, part := range []string{"default-src 'none'", "form-action 'self';", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, part) {
			t.Errorf("policy %q lacks %q", csp, part)
		}
	}
	for header, want := range map[string]string{
		"Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "X-Content-Type-Options": "nosniff",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestUnknownPathsAre404(t *testing.T) {
	h := newServer(t, &fakeConn{}, &fakeReader{}, nil)
	for _, target := range []string{"/status", "/callback/other", "/connect/monzo/x", "/.env"} {
		if rec := do(h, http.MethodGet, target, signedIn(nil)); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", target, rec.Code)
		}
	}
}

// The exchange replaces the previous connection at the bank the moment it is sent. If the browser
// closing the tab cancelled it, the new token would be issued and never stored.
func TestCallbackIsNotCancelledWhenTheBrowserGoesAway(t *testing.T) {
	conn := &fakeConn{}
	h := newServer(t, conn, &fakeReader{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	var cancelled bool
	var hasDeadline bool
	conn.onCallback = func(inner context.Context) {
		cancel() // the client disconnects while the exchange is in flight
		cancelled = inner.Err() != nil
		_, hasDeadline = inner.Deadline()
	}
	req := httptest.NewRequest(http.MethodGet, "/callback/monzo?code=c&state=s", nil).WithContext(ctx)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if conn.callbackCalls != 1 {
		t.Fatalf("callback calls = %d, want 1", conn.callbackCalls)
	}
	if cancelled {
		t.Fatal("the connector's context was cancelled with the request")
	}
	if !hasDeadline {
		t.Fatal("the connector's context has no deadline, so a hung exchange would never end")
	}
}

func assertStyledErrorPage(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, wantStatus, rec.Body.String())
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<a href="/">`) {
		t.Fatalf("error page lacks a link back to /: %s", body)
	}
	start, end := strings.Index(body, "<style>"), strings.Index(body, "</style>")
	if start < 0 || end <= start {
		t.Fatalf("error page lacks inline <style>: %s", body)
	}
	sum := sha256.Sum256([]byte(body[start+len("<style>") : end]))
	wantHash := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, wantHash) {
		t.Fatalf("CSP %q does not allow error page style %s", csp, wantHash)
	}
}

func TestOAuthErrorsAndStatusReadFailureRenderStyledHTMLWithLinkHome(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		target     string
		header     map[string]string
		setup      func(ts *threeSources)
		wantStatus int
		forbidText []string
	}{
		{
			name:       "connect cross-site",
			method:     http.MethodPost,
			target:     "/connect/monzo",
			header:     signedIn(map[string]string{"Sec-Fetch-Site": "cross-site"}),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "connect authorise error",
			method:     http.MethodPost,
			target:     "/connect/monzo",
			header:     signedIn(map[string]string{"Sec-Fetch-Site": "same-origin"}),
			setup:      func(ts *threeSources) { ts.monzo.authoriseErr = errors.New("secret-auth-err") },
			wantStatus: http.StatusInternalServerError,
			forbidText: []string{"secret-auth-err"},
		},
		{
			name:       "connect unusable link",
			method:     http.MethodPost,
			target:     "/connect/monzo",
			header:     signedIn(map[string]string{"Sec-Fetch-Site": "same-origin"}),
			setup:      func(ts *threeSources) { ts.monzo.url = "ftp://auth.bank.test/" },
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "monzo callback bank declined",
			method:     http.MethodGet,
			target:     "/callback/monzo?error=access_denied&error_description=CANARY-DESC&state=CANARY-STATE",
			wantStatus: http.StatusBadRequest,
			forbidText: []string{"access_denied", "CANARY-DESC", "CANARY-STATE"},
		},
		{
			name:       "monzo callback missing state",
			method:     http.MethodGet,
			target:     "/callback/monzo?code=CANARY-CODE",
			wantStatus: http.StatusBadRequest,
			forbidText: []string{"CANARY-CODE"},
		},
		{
			name:       "monzo callback missing code",
			method:     http.MethodGet,
			target:     "/callback/monzo?state=CANARY-STATE",
			wantStatus: http.StatusBadRequest,
			forbidText: []string{"CANARY-STATE"},
		},
		{
			name:       "monzo callback refused",
			method:     http.MethodGet,
			target:     "/callback/monzo?code=c&state=s",
			setup:      func(ts *threeSources) { ts.monzo.callbackErr = errRefused },
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "monzo callback exchange failed",
			method:     http.MethodGet,
			target:     "/callback/monzo?code=c&state=s",
			setup:      func(ts *threeSources) { ts.monzo.callbackErr = errors.New("CANARY-EXCHANGE-ERR") },
			wantStatus: http.StatusBadGateway,
			forbidText: []string{"CANARY-EXCHANGE-ERR"},
		},
		{
			name:       "shared callback bank declined",
			method:     http.MethodGet,
			target:     "/callback/truelayer?error=access_denied&state=s",
			wantStatus: http.StatusBadRequest,
			forbidText: []string{"access_denied"},
		},
		{
			name:       "shared callback missing state",
			method:     http.MethodGet,
			target:     "/callback/truelayer?code=c",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "shared callback missing code",
			method:     http.MethodGet,
			target:     "/callback/truelayer?state=s",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "shared callback attempt unusable",
			method:     http.MethodGet,
			target:     "/callback/truelayer?code=c&state=never-issued",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "shared callback attempt read error",
			method:     http.MethodGet,
			target:     "/callback/truelayer?code=c&state=s",
			setup:      func(ts *threeSources) { ts.read.attemptErr = errors.New("db.internal.test down") },
			wantStatus: http.StatusServiceUnavailable,
			forbidText: []string{"db.internal.test"},
		},
		{
			name:       "shared callback source outside group",
			method:     http.MethodGet,
			target:     "/callback/truelayer?code=c&state=MONZO-STATE",
			setup:      func(ts *threeSources) { ts.attempt("MONZO-STATE", "monzo") },
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "shared callback refused",
			method: http.MethodGet,
			target: "/callback/truelayer?code=c&state=LLOYDS-STATE",
			setup: func(ts *threeSources) {
				ts.attempt("LLOYDS-STATE", srcLloyds)
				ts.lloyds.callbackErr = errRefused
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:   "shared callback exchange failed",
			method: http.MethodGet,
			target: "/callback/truelayer?code=c&state=LLOYDS-STATE",
			setup: func(ts *threeSources) {
				ts.attempt("LLOYDS-STATE", srcLloyds)
				ts.lloyds.callbackErr = errors.New("CANARY-TL-ERR")
			},
			wantStatus: http.StatusBadGateway,
			forbidText: []string{"CANARY-TL-ERR"},
		},
		{
			name:       "status page sync status error",
			method:     http.MethodGet,
			target:     "/",
			header:     signedIn(nil),
			setup:      func(ts *threeSources) { ts.read.readErr = errors.New("db.internal.test unreachable") },
			wantStatus: http.StatusServiceUnavailable,
			forbidText: []string{"db.internal.test"},
		},
		{
			name:       "status page coverage error",
			method:     http.MethodGet,
			target:     "/",
			header:     signedIn(nil),
			setup:      func(ts *threeSources) { ts.read.coverageErr = errors.New("coverage.internal.test unreachable") },
			wantStatus: http.StatusServiceUnavailable,
			forbidText: []string{"coverage.internal.test"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := newThree(t, nil)
			if tc.setup != nil {
				tc.setup(ts)
			}
			rec := do(ts.h, tc.method, tc.target, tc.header)
			assertStyledErrorPage(t, rec, tc.wantStatus)
			for _, bad := range tc.forbidText {
				if strings.Contains(rec.Body.String(), bad) {
					t.Errorf("error page leaked %q: %s", bad, rec.Body.String())
				}
			}
		})
	}
}

func TestMonzoCallbackErrorNeverReachesTheConnector(t *testing.T) {
	conn := &fakeConn{}
	h := newServer(t, conn, &fakeReader{}, nil)
	rec := do(h, http.MethodGet, "/callback/monzo?error=access_denied&code=c&state=s", nil)
	assertStyledErrorPage(t, rec, http.StatusBadRequest)
	if conn.callbackCalls != 0 {
		t.Fatalf("callbackCalls = %d, want 0", conn.callbackCalls)
	}
	if strings.Contains(rec.Body.String(), "access_denied") {
		t.Fatalf("page echoed error code: %s", rec.Body.String())
	}
}

func TestStatusPageShowsErrorCategoryOnlyForFailedOrPartialRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcome  *string
		category *string
		want     string
		forbid   string
	}{
		{name: "failed with category", outcome: new("failed"), category: new("timeout"), want: "<dt>Last run</dt><dd>failed (timeout)</dd>"},
		{name: "partial with category", outcome: new("partial"), category: new("rate_limited"), want: "<dt>Last run</dt><dd>partial (rate_limited)</dd>"},
		{name: "failed without category", outcome: new("failed"), want: "<dt>Last run</dt><dd>failed</dd>"},
		{name: "ok hides category", outcome: new("ok"), category: new("rate_limited"), want: "<dt>Last run</dt><dd>ok</dd>", forbid: "rate_limited"},
		{name: "no run", want: "<dt>Last run</dt><dd>none</dd>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := &fakeReader{sources: []store.SyncStatusRow{{
				Source: "monzo", ConsentState: new(store.ConsentActive),
				LastRunOutcome: tc.outcome, LastRunErrorCategory: tc.category,
			}}}
			body := do(newServer(t, &fakeConn{}, read, nil), http.MethodGet, "/", signedIn(nil)).Body.String()
			if !strings.Contains(body, tc.want) {
				t.Errorf("page lacks %q:\n%s", tc.want, body)
			}
			if tc.forbid != "" && strings.Contains(body, tc.forbid) {
				t.Errorf("page unexpectedly shows %q:\n%s", tc.forbid, body)
			}
		})
	}
}

func TestStatusPageLostAndExpiredConsentShowPlainReasonAndConnectNotice(t *testing.T) {
	const (
		connectNotice   = "CONNECT-NOTICE-FIRST"
		reconnectNotice = "RECONNECT-REPLACE-WARNING"
	)
	src := monzoSource(&fakeConn{})
	src.ConnectNotice = connectNotice
	src.ReconnectNotice = reconnectNotice

	for _, tc := range []struct {
		name      string
		state     string
		reason    *string
		wantText  string
		forbid    string
		wantConn  bool
		wantReCon bool
	}{
		{name: "lost access_denied", state: store.ConsentLost, reason: new(string(consent.ReasonAccessDenied)), wantText: "lost (the bank denied access)", wantConn: true},
		{name: "lost refresh_rejected", state: store.ConsentLost, reason: new(string(consent.ReasonRefreshRejected)), wantText: "lost (the bank rejected the token refresh)", wantConn: true},
		{name: "lost approval_timeout", state: store.ConsentLost, reason: new(string(consent.ReasonApprovalTimeout)), wantText: "lost (approval in the bank app timed out)", wantConn: true},
		{name: "lost token_missing", state: store.ConsentLost, reason: new(string(consent.ReasonTokenMissing)), wantText: "lost (the stored token is missing)", wantConn: true},
		{name: "lost insufficient_permissions", state: store.ConsentLost, reason: new(string(consent.ReasonInsufficientPermissions)), wantText: "lost (the bank did not grant all required permissions)", wantConn: true},
		{name: "expired expected_expiry_passed", state: store.ConsentExpired, reason: new("expected_expiry_passed"), wantText: "expired (the consent reached its expiry date)", wantConn: true},
		{name: "lost unknown reason falls back safely", state: store.ConsentLost, reason: new("CANARY_RAW_REASON"), wantText: "lost (reason unknown)", forbid: "CANARY_RAW_REASON", wantConn: true},
		{name: "lost nil reason", state: store.ConsentLost, wantText: "<dt>Consent</dt><dd>lost</dd>", wantConn: true},
		{name: "active shows reconnect notice", state: store.ConsentActive, wantText: "<dt>Consent</dt><dd>active</dd>", wantReCon: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := &fakeReader{sources: []store.SyncStatusRow{{
				Source: "monzo", ConsentState: new(tc.state), EndReason: tc.reason,
			}}}
			srv, err := New(options(io.Discard, src), read)
			if err != nil {
				t.Fatal(err)
			}
			body := do(srv.Handler(), http.MethodGet, "/", signedIn(nil)).Body.String()
			if !strings.Contains(body, tc.wantText) {
				t.Errorf("page lacks %q:\n%s", tc.wantText, body)
			}
			if tc.forbid != "" && strings.Contains(body, tc.forbid) {
				t.Errorf("page leaked %q:\n%s", tc.forbid, body)
			}
			if got := strings.Contains(body, connectNotice); got != tc.wantConn {
				t.Errorf("shows connect notice = %v, want %v", got, tc.wantConn)
			}
			if got := strings.Contains(body, reconnectNotice); got != tc.wantReCon {
				t.Errorf("shows reconnect notice = %v, want %v", got, tc.wantReCon)
			}
		})
	}
}

func TestStatusPageAwaitingApprovalShowsInstructionAndRefreshesEvery10Seconds(t *testing.T) {
	const refreshTag = `<meta http-equiv="refresh" content="10">`
	for _, tc := range []struct {
		name        string
		sources     []store.SyncStatusRow
		wantRefresh bool
	}{
		{name: "not connected"},
		{name: "active", sources: []store.SyncStatusRow{{Source: "monzo", ConsentState: new(store.ConsentActive)}}},
		{name: "lost", sources: []store.SyncStatusRow{{Source: "monzo", ConsentState: new(store.ConsentLost)}}},
		{name: "expired", sources: []store.SyncStatusRow{{Source: "monzo", ConsentState: new(store.ConsentExpired)}}},
		{name: "replaced", sources: []store.SyncStatusRow{{Source: "monzo", ConsentState: new(store.ConsentReplaced)}}},
		{name: "awaiting_approval", sources: []store.SyncStatusRow{{Source: "monzo", ConsentState: new(store.ConsentAwaitingApproval)}}, wantRefresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := do(newServer(t, &fakeConn{}, &fakeReader{sources: tc.sources}, nil), http.MethodGet, "/", signedIn(nil)).Body.String()
			if got := strings.Contains(body, `<meta http-equiv="refresh"`); got != tc.wantRefresh {
				t.Errorf("has meta refresh = %v, want %v\n%s", got, tc.wantRefresh, body)
			}
			if tc.wantRefresh && !strings.Contains(body, refreshTag) {
				t.Errorf("lacks %s:\n%s", refreshTag, body)
			}
			hasPrompt := strings.Contains(strings.ToLower(body), "approve") && strings.Contains(strings.ToLower(body), "bank app")
			if hasPrompt != tc.wantRefresh {
				t.Errorf("has bank app approval prompt = %v, want %v\n%s", hasPrompt, tc.wantRefresh, body)
			}
		})
	}

	// Multiple sources: refreshes when any configured source is awaiting approval.
	ts := newThree(t, nil)
	ts.read.sources = []store.SyncStatusRow{
		{Source: "monzo", ConsentState: new(store.ConsentActive)},
		{Source: srcLloyds, ConsentState: new(store.ConsentAwaitingApproval)},
	}
	body := do(ts.h, http.MethodGet, "/", signedIn(nil)).Body.String()
	if !strings.Contains(body, refreshTag) {
		t.Errorf("multi-source page lacks %s when one source awaits approval", refreshTag)
	}
}

func extractStyle(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, "<style>")
	end := strings.Index(body, "</style>")
	if start < 0 || end <= start {
		t.Fatalf("page lacks inline <style>: %s", body)
	}
	return body[start+len("<style>") : end]
}

func wcagLuminance(t *testing.T, hex string) float64 {
	t.Helper()
	h := strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(h) == 3 {
		h = fmt.Sprintf("%c%c%c%c%c%c", h[0], h[0], h[1], h[1], h[2], h[2])
	}
	if len(h) != 6 {
		t.Fatalf("unexpected hex color %q", hex)
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		t.Fatalf("parse hex color %q: %v", hex, err)
	}
	lin := func(channel uint64) float64 {
		s := float64(channel&0xff) / 255.0
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(v>>16) + 0.7152*lin(v>>8) + 0.0722*lin(v)
}

func contrastRatio(l1, l2 float64) float64 {
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05)
}

func TestStatusCSSNoteContrastMeetsWCAGAA(t *testing.T) {
	h := newServer(t, &fakeConn{}, &fakeReader{}, nil)
	rec := do(h, http.MethodGet, "/", signedIn(nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	css := extractStyle(t, rec.Body.String())

	darkRe := regexp.MustCompile(`(?s)@media\s*\(\s*prefers-color-scheme:\s*dark\s*\)\s*\{(.*?)\n\}`)
	darkMatch := darkRe.FindStringSubmatch(css)
	if darkMatch == nil {
		t.Fatalf("CSS lacks @media (prefers-color-scheme: dark) block:\n%s", css)
	}
	lightCSS := darkRe.ReplaceAllString(css, "")
	noteColorRe := regexp.MustCompile(`\.note\s*\{[^}]*\bcolor:\s*(#[0-9a-fA-F]{3,6})\b`)

	lightMatch := noteColorRe.FindStringSubmatch(lightCSS)
	if lightMatch == nil {
		t.Fatalf("light CSS lacks .note color rule:\n%s", lightCSS)
	}
	darkColorMatch := noteColorRe.FindStringSubmatch(darkMatch[1])
	if darkColorMatch == nil {
		t.Fatalf("dark media query lacks .note color rule:\n%s", darkMatch[1])
	}

	lightColor, darkColor := lightMatch[1], darkColorMatch[1]
	if strings.EqualFold(lightColor, darkColor) {
		t.Fatalf("light and dark .note colors should differ, both are %s", lightColor)
	}

	lightRatio := contrastRatio(wcagLuminance(t, lightColor), wcagLuminance(t, "#ffffff"))
	darkRatio := contrastRatio(wcagLuminance(t, darkColor), wcagLuminance(t, "#121212"))
	if lightRatio < 4.5 {
		t.Errorf("light .note color %s on #ffffff has contrast %.2f:1, want >= 4.5:1", lightColor, lightRatio)
	}
	if darkRatio < 4.5 {
		t.Errorf("dark .note color %s on #121212 has contrast %.2f:1, want >= 4.5:1", darkColor, darkRatio)
	}
}

func TestStatusPageTableHasLabelledFocusableScrollContainer(t *testing.T) {
	read := &fakeReader{
		coverage: []store.CoverageRow{
			{
				AccountSlug: "monzo-current", Feed: "api", Source: "monzo",
				TransactionCount: 42, ReconciliationState: store.StateReconciled,
			},
		},
	}
	h := newServer(t, &fakeConn{}, read, nil)
	rec := do(h, http.MethodGet, "/", signedIn(nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	body := rec.Body.String()
	css := extractStyle(t, body)

	wrapRe := regexp.MustCompile(`(?s)<div\b([^>]*)>\s*<table>.*?</table>\s*</div>`)
	m := wrapRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("accounts table is not wrapped in a container div:\n%s", body)
	}
	attrs := m[1]
	for _, want := range []string{`class="table-wrap"`, `role="region"`, `tabindex="0"`} {
		if !strings.Contains(attrs, want) {
			t.Errorf("table scroll container attrs %q lack %s", attrs, want)
		}
	}
	if !strings.Contains(attrs, `aria-label="`) && !strings.Contains(attrs, `aria-labelledby="`) {
		t.Errorf("table scroll container attrs %q lack aria-label or aria-labelledby", attrs)
	}

	cssWrapRe := regexp.MustCompile(`\.table-wrap\s*\{([^}]*)\}`)
	cm := cssWrapRe.FindStringSubmatch(css)
	if cm == nil {
		t.Fatalf("CSS lacks .table-wrap rule:\n%s", css)
	}
	for _, prop := range []string{"overflow-x: auto", "max-width: 100%"} {
		if !strings.Contains(cm[1], prop) {
			t.Errorf(".table-wrap rule %q lacks %q", cm[1], prop)
		}
	}
}

func TestPagesHaveDescriptiveTitlesAndAccessibleStructure(t *testing.T) {
	pages := []struct {
		name       string
		method     string
		target     string
		header     map[string]string
		readErr    error
		wantStatus int
		wantTitle  string
	}{
		{
			name:       "status",
			method:     http.MethodGet,
			target:     "/",
			header:     signedIn(nil),
			wantStatus: http.StatusOK,
			wantTitle:  "Status - finstore",
		},
		{
			name:       "redirect",
			method:     http.MethodPost,
			target:     "/connect/monzo",
			header:     signedIn(map[string]string{"Sec-Fetch-Site": "same-origin"}),
			wantStatus: http.StatusOK,
			wantTitle:  "Redirecting to bank - finstore",
		},
		{
			name:       "bad request",
			method:     http.MethodGet,
			target:     "/callback/monzo",
			wantStatus: http.StatusBadRequest,
			wantTitle:  "Bad Request - finstore",
		},
		{
			name:       "service unavailable",
			method:     http.MethodGet,
			target:     "/",
			header:     signedIn(nil),
			readErr:    errors.New("status read failed"),
			wantStatus: http.StatusServiceUnavailable,
			wantTitle:  "Service Unavailable - finstore",
		},
	}

	titleRe := regexp.MustCompile(`<title>([^<]*)</title>`)
	mainH1Re := regexp.MustCompile(`(?s)<main>.*?<h1>[^<]+</h1>.*?</main>`)
	const viewportMeta = `<meta name="viewport" content="width=device-width, initial-scale=1">`

	for _, tc := range pages {
		t.Run(tc.name, func(t *testing.T) {
			h := newServer(t, &fakeConn{}, &fakeReader{readErr: tc.readErr}, nil)
			rec := do(h, tc.method, tc.target, tc.header)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			body := rec.Body.String()
			titles := titleRe.FindAllStringSubmatch(body, -1)
			if len(titles) != 1 {
				t.Errorf("rendered %d titles, want 1", len(titles))
			} else if got := titles[0][1]; got != tc.wantTitle {
				t.Errorf("title = %q, want %q", got, tc.wantTitle)
			}
			if !strings.Contains(body, viewportMeta) {
				t.Errorf("%s page lacks %s:\n%s", tc.name, viewportMeta, body)
			}
			if !mainH1Re.MatchString(body) {
				t.Errorf("%s page lacks <main> landmark containing <h1>:\n%s", tc.name, body)
			}
			css := extractStyle(t, body)
			sum := sha256.Sum256([]byte(css))
			wantHash := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
			csp := rec.Header().Get("Content-Security-Policy")
			if !strings.Contains(csp, wantHash) {
				t.Errorf("%s page CSP %q lacks style hash %s", tc.name, csp, wantHash)
			}
		})
	}
}

// AC1: the Sync now button and its form appear only for sources whose consent is active.
func TestStatusPageShowsSyncNowOnlyForActiveConsent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    *string
		wantSync bool
	}{
		{name: "not connected", state: nil, wantSync: false},
		{name: "awaiting_approval", state: new(store.ConsentAwaitingApproval), wantSync: false},
		{name: "active", state: new(store.ConsentActive), wantSync: true},
		{name: "lost", state: new(store.ConsentLost), wantSync: false},
		{name: "expired", state: new(store.ConsentExpired), wantSync: false},
		{name: "replaced", state: new(store.ConsentReplaced), wantSync: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sources []store.SyncStatusRow
			if tc.state != nil {
				sources = []store.SyncStatusRow{{Source: "monzo", ConsentState: tc.state}}
			}
			body := do(newServer(t, &fakeConn{}, &fakeReader{sources: sources}, nil), http.MethodGet, "/", signedIn(nil)).Body.String()
			if got := strings.Contains(body, `action="/sync/monzo"`); got != tc.wantSync {
				t.Errorf("has sync form = %v, want %v\n%s", got, tc.wantSync, body)
			}
			if got := strings.Contains(body, ">Sync now<"); got != tc.wantSync {
				t.Errorf("has Sync now button = %v, want %v\n%s", got, tc.wantSync, body)
			}
		})
	}
}

// A same-origin POST triggers Sync and redirects 303 with a result marker; a cross-site POST gets
// 400 without triggering Sync, a disallowed user gets 404, and GET gets 405.
func TestSyncRouteEnforcesAllowListSameOriginAndRedirects303(t *testing.T) {
	for _, site := range []string{"", "cross-site", "same-site", "none"} {
		conn := &fakeConn{}
		h := newServer(t, conn, &fakeReader{}, nil)
		rec := do(h, http.MethodPost, "/sync/monzo", signedIn(map[string]string{"Sec-Fetch-Site": site}))
		assertStyledErrorPage(t, rec, http.StatusBadRequest)
		if conn.syncCalls != 0 {
			t.Errorf("Sec-Fetch-Site %q triggered sync", site)
		}
	}

	conn := &fakeConn{}
	h := newServer(t, conn, &fakeReader{}, nil)
	if rec := do(h, http.MethodPost, "/sync/monzo", map[string]string{authHeader: "other@example.com", "Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusNotFound {
		t.Errorf("disallowed user: %d, want 404", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/sync/monzo", signedIn(map[string]string{"Sec-Fetch-Site": "same-origin"})); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /sync/monzo: %d, want 405", rec.Code)
	}
	if conn.syncCalls != 0 {
		t.Fatalf("refused requests triggered %d sync calls", conn.syncCalls)
	}

	rec := do(h, http.MethodPost, "/sync/monzo", signedIn(map[string]string{"Sec-Fetch-Site": "same-origin"}))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?sync=started" {
		t.Fatalf("same-origin POST /sync/monzo: %d to %q, want 303 to /?sync=started", rec.Code, rec.Header().Get("Location"))
	}
	if conn.syncCalls != 1 {
		t.Fatalf("syncCalls = %d, want 1", conn.syncCalls)
	}
}
