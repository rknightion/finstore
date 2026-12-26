package app_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rknightion/finstore/internal/app"
	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/monzo"
	"github.com/rknightion/finstore/internal/monzotest"
	"github.com/rknightion/finstore/internal/testpg"
	"github.com/rknightion/finstore/internal/truelayer"
	"github.com/rknightion/finstore/internal/truelayertest"
)

// pathGate wraps a fake bank HTTP handler so a test can pause one matching bank call in flight,
// assert immediate HTTP responses and concurrency guards while it runs, and then release it.
type pathGate struct {
	next    http.Handler
	mu      sync.Mutex
	path    string
	hit     chan struct{}
	release chan struct{}
}

func (g *pathGate) arm(path string) (hit <-chan struct{}, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.release != nil {
		select {
		case <-g.release:
		default:
			close(g.release)
		}
	}
	h := make(chan struct{})
	rel := make(chan struct{})
	g.path = path
	g.hit = h
	g.release = rel
	var once sync.Once
	return h, func() { once.Do(func() { close(rel) }) }
}

func (g *pathGate) disarm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.path = ""
	if g.release != nil {
		select {
		case <-g.release:
		default:
			close(g.release)
		}
		g.release = nil
	}
}

func (g *pathGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	var hit, rel chan struct{}
	if g.path != "" && r.URL.Path == g.path {
		g.path = ""
		hit = g.hit
		rel = g.release
	}
	g.mu.Unlock()
	if hit != nil {
		close(hit)
		select {
		case <-rel:
		case <-r.Context().Done():
		}
	}
	g.next.ServeHTTP(w, r)
}

func TestSyncNowEndToEndAndConcurrency(t *testing.T) {
	super := testpg.Migrated(t, ledger.NormaliserRev)
	now := time.Now()

	mfake := monzotest.New(monzotest.WithClock(time.Now))
	mfake.AddAccount(monzotest.Account{ID: monzoPersonalID, Type: "uk_retail", Description: "made-up",
		Created: now.AddDate(0, 0, -30), SortCode: "223344", AccountNumber: "11111111"})
	mfake.GenerateTransactions(monzoPersonalID, 3, now.AddDate(0, 0, -10), now.Add(-time.Hour), 1)
	mgate := &pathGate{next: mfake}
	msrv := httptest.NewServer(mgate)
	t.Cleanup(msrv.Close)
	t.Cleanup(mgate.disarm)

	tfake := truelayertest.New(truelayertest.WithClock(time.Now))
	tfake.AddAccount(truelayer.ConnLloyds, truelayertest.Account{ID: lloydsJointID, Type: "TRANSACTION",
		DisplayName: "Joint", SortCode: "11-22-33", Number: "12345678", Opening: 50000})
	tfake.AddTransaction(truelayer.ConnLloyds, lloydsJointID, truelayertest.Transaction{
		Date: civilDate(2024, 8, 22), Amount: -1230, Description: "MADE UP SHOP",
	})
	tgate := &pathGate{next: tfake}
	tsrv := httptest.NewServer(tgate)
	t.Cleanup(tsrv.Close)
	t.Cleanup(tgate.disarm)

	cfg := tlEnv(t, super, msrv.URL, tsrv.URL)
	w := &tlWorld{
		world: &world{
			t: t, super: super, cfg: cfg, fake: mfake, stderr: &syncBuffer{},
			client: &http.Client{
				Timeout:       30 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			},
		},
		tl: tfake, workers: map[string]*truelayer.Worker{},
	}

	var approve sync.Once
	listening := make(chan net.Addr, 1)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- app.Serve(ctx, app.Env{Cfg: cfg, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: w.stderr, Now: time.Now},
			&app.Hooks{
				NoSchedule: true,
				Listening:  func(a net.Addr) { listening <- a },
				Worker:     func(mw *monzo.Worker) { w.world.worker = mw },
				MonzoOptions: func(o *monzo.Options) {
					o.Sleep = func(ctx context.Context, _ time.Duration) error {
						approve.Do(mfake.Approve)
						return ctx.Err()
					}
				},
				TrueLayerWorker: func(tw *truelayer.Worker) {
					w.mu.Lock()
					w.workers[tw.Source()] = tw
					w.mu.Unlock()
				},
			})
	}()
	stopped := false
	stopServer := func() int {
		if stopped {
			return -1
		}
		stopped = true
		mgate.disarm()
		tgate.disarm()
		stop()
		select {
		case code := <-done:
			return code
		case <-time.After(60 * time.Second):
			t.Fatal("serve did not stop")
			return -1
		}
	}
	t.Cleanup(func() { stopServer() })

	select {
	case a := <-listening:
		w.addr = a.String()
	case code := <-done:
		t.Fatalf("serve exited %d before listening: %s", code, w.stderr.String())
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not start listening")
	}

	// Connect Monzo and Lloyds (leave Monzo TrueLayer disconnected).
	monzoLink := w.connectLink("/connect/monzo")
	mfake.RegisterCode("code_sync_monzo")
	if resp := w.get("/callback/monzo?code=code_sync_monzo&state="+url.QueryEscape(monzoLink.Query().Get("state")), false); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Monzo callback: %d", resp.StatusCode)
	}
	w.world.worker.Wait()

	lloydsLink := w.connectLink("/connect/truelayer/ob-lloyds")
	code, state, err := tfake.Authorise(lloydsLink.String())
	if err != nil {
		t.Fatal(err)
	}
	if resp := w.get("/callback/truelayer?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), false); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Lloyds callback: %d", resp.StatusCode)
	}
	w.worker(srcLloyds).Wait()

	// AC1: status page has Sync now only for the active sources (Monzo and Lloyds), not unconnected TrueLayer Monzo.
	page := body(t, w.get("/", true))
	for _, want := range []string{`action="/sync/monzo"`, `action="/sync/truelayer/ob-lloyds"`, ">Sync now<"} {
		if !strings.Contains(page, want) {
			t.Fatalf("status page lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, `action="/sync/truelayer/ob-monzo"`) {
		t.Fatalf("disconnected TrueLayer Monzo shows Sync now:\n%s", page)
	}

	const started, running = "Sync started", "A sync is already running"
	checkNotice := func(path string, resp *http.Response, want, unwanted string) {
		t.Helper()
		location := resp.Header.Get("Location")
		u, err := url.Parse(location)
		if resp.StatusCode != http.StatusSeeOther || err != nil || u.Path != "/" || u.Host != "" || u.Scheme != "" {
			t.Fatalf("POST %s: %d to %q, want 303 to the local status page", path, resp.StatusCode, location)
		}
		landing := w.get(location, true)
		if page := body(t, landing); landing.StatusCode != http.StatusOK || !strings.Contains(page, want) || strings.Contains(page, unwanted) {
			t.Errorf("POST %s then GET: %d, want 200 showing %q only", path, landing.StatusCode, want)
		}
	}
	const unknownSync = "unrecognised-sync-outcome"
	unknownLanding := w.get("/?sync="+unknownSync, true)
	if page := body(t, unknownLanding); unknownLanding.StatusCode != http.StatusOK || strings.Contains(page, started) ||
		strings.Contains(page, running) || strings.Contains(page, unknownSync) {
		t.Errorf("GET with an unknown sync marker: %d, want 200 with no notice", unknownLanding.StatusCode)
	}

	// AC3: disallowed user gets 404 and cross-site POST gets 400, with zero bank calls.
	mBefore := len(mfake.Requests())
	tBefore := len(tfake.Requests())
	if resp := w.send(http.MethodPost, "/sync/monzo", "other@example.com", "same-origin"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disallowed POST /sync/monzo: %d, want 404", resp.StatusCode)
	}
	if resp := w.send(http.MethodPost, "/sync/monzo", ownerEmail, "cross-site"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-site POST /sync/monzo: %d, want 400", resp.StatusCode)
	}
	if resp := w.send(http.MethodPost, "/sync/truelayer/ob-lloyds", "other@example.com", "same-origin"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disallowed POST /sync/truelayer/ob-lloyds: %d, want 404", resp.StatusCode)
	}
	if resp := w.send(http.MethodPost, "/sync/truelayer/ob-lloyds", ownerEmail, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing Sec-Fetch-Site POST /sync/truelayer/ob-lloyds: %d, want 400", resp.StatusCode)
	}
	if len(mfake.Requests()) != mBefore || len(tfake.Requests()) != tBefore {
		t.Fatal("refused POST /sync made a bank call")
	}

	// AC2 & AC4 (Monzo): POST /sync/monzo returns 303 immediately while the bank call is paused,
	// deduplicates a second POST and a concurrent RunScheduled call, and persists the new transaction.
	mfake.AddTransaction(monzotest.Transaction{
		AccountID: monzoPersonalID, Amount: -1500, Currency: "GBP",
		Created: now.Add(-10 * time.Minute), Settled: now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		Description: "SYNC-NOW-MONZO-TXN",
	})
	monzoRunsBefore := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = 'monzo'`)
	hit, release := mgate.arm("/accounts")
	const monzoSyncPath = "/sync/monzo"
	checkNotice(monzoSyncPath, w.send(http.MethodPost, monzoSyncPath, ownerEmail, "same-origin"), started, running)
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("background Monzo sync did not reach /accounts")
	}

	// Second on-demand POST and scheduled run while Monzo sync is in progress start no second run,
	// while a different source (Lloyds) can still be triggered and completes after Monzo releases the lock.
	lloydsCrossBefore := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = $1`, srcLloyds)
	checkNotice(monzoSyncPath, w.send(http.MethodPost, monzoSyncPath, ownerEmail, "same-origin"), running, started)
	if err := w.world.worker.RunScheduled(context.Background(), monzo.KindHourly); err != nil {
		release()
		t.Fatalf("concurrent Monzo RunScheduled: %v", err)
	}
	if rl := w.send(http.MethodPost, "/sync/truelayer/ob-lloyds", ownerEmail, "same-origin"); rl.StatusCode != http.StatusSeeOther {
		release()
		t.Fatalf("cross-source POST /sync/truelayer/ob-lloyds while Monzo sync running: %d, want 303", rl.StatusCode)
	}
	release()
	w.world.worker.Wait()
	w.worker(srcLloyds).Wait()

	if got := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = 'monzo'`); got != monzoRunsBefore+1 {
		t.Fatalf("Monzo runs after concurrent on-demand + scheduled: %d, want %d", got, monzoRunsBefore+1)
	}
	if got := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = $1`, srcLloyds); got != lloydsCrossBefore+1 {
		t.Fatalf("Lloyds runs after cross-source trigger during Monzo sync: %d, want %d", got, lloydsCrossBefore+1)
	}
	if got := w.queryInt(`SELECT count(*) FROM agent.transactions WHERE description = 'SYNC-NOW-MONZO-TXN'`); got != 1 {
		t.Fatalf("new Monzo transaction count = %d, want 1", got)
	}

	// AC4 (Monzo scheduled in progress): POST /sync/monzo while RunScheduled is in progress starts no second run.
	monzoRunsBefore = w.queryInt(`SELECT count(*) FROM sync.run WHERE source = 'monzo'`)
	hit, release = mgate.arm("/accounts")
	schedDone := make(chan error, 1)
	go func() { schedDone <- w.world.worker.RunScheduled(context.Background(), monzo.KindHourly) }()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("scheduled Monzo sync did not reach /accounts")
	}
	if resp := w.send(http.MethodPost, "/sync/monzo", ownerEmail, "same-origin"); resp.StatusCode != http.StatusSeeOther {
		release()
		t.Fatalf("POST /sync/monzo during scheduled run: %d, want 303", resp.StatusCode)
	}
	release()
	if err := <-schedDone; err != nil {
		t.Fatalf("Monzo RunScheduled: %v", err)
	}
	w.world.worker.Wait()
	if got := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = 'monzo'`); got != monzoRunsBefore+1 {
		t.Fatalf("Monzo runs after POST during scheduled: %d, want %d", got, monzoRunsBefore+1)
	}

	// AC2 & AC4 (TrueLayer): POST /sync/truelayer/ob-lloyds returns 303 immediately, blocks a second
	// POST and a concurrent RunScheduled call, and persists the new Lloyds transaction.
	tfake.AddTransaction(truelayer.ConnLloyds, lloydsJointID, truelayertest.Transaction{
		Date: now.AddDate(0, 0, -1), Amount: -2500, Description: "SYNC-NOW-LLOYDS-TXN",
	})
	lloydsRunsBefore := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = $1`, srcLloyds)
	hit, release = tgate.arm("/data/v1/accounts")
	const lloydsSyncPath = "/sync/truelayer/ob-lloyds"
	checkNotice(lloydsSyncPath, w.send(http.MethodPost, lloydsSyncPath, ownerEmail, "same-origin"), started, running)
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("background Lloyds sync did not reach /data/v1/accounts")
	}

	checkNotice(lloydsSyncPath, w.send(http.MethodPost, lloydsSyncPath, ownerEmail, "same-origin"), running, started)
	if err := w.worker(srcLloyds).RunScheduled(context.Background()); err != nil {
		release()
		t.Fatalf("concurrent Lloyds RunScheduled: %v", err)
	}
	release()
	w.worker(srcLloyds).Wait()

	if got := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = $1`, srcLloyds); got != lloydsRunsBefore+1 {
		t.Fatalf("Lloyds runs after concurrent on-demand + scheduled: %d, want %d", got, lloydsRunsBefore+1)
	}
	if got := w.queryInt(`SELECT count(*) FROM agent.transactions WHERE description = 'SYNC-NOW-LLOYDS-TXN'`); got != 1 {
		t.Fatalf("new Lloyds transaction count = %d, want 1", got)
	}

	// AC4 (TrueLayer scheduled in progress): POST /sync/truelayer/ob-lloyds while RunScheduled is in
	// progress starts no second run.
	lloydsRunsBefore = w.queryInt(`SELECT count(*) FROM sync.run WHERE source = $1`, srcLloyds)
	hit, release = tgate.arm("/data/v1/accounts")
	schedDone = make(chan error, 1)
	go func() { schedDone <- w.worker(srcLloyds).RunScheduled(context.Background()) }()
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("scheduled Lloyds sync did not reach /data/v1/accounts")
	}
	if resp := w.send(http.MethodPost, "/sync/truelayer/ob-lloyds", ownerEmail, "same-origin"); resp.StatusCode != http.StatusSeeOther {
		release()
		t.Fatalf("POST /sync/truelayer/ob-lloyds during scheduled run: %d, want 303", resp.StatusCode)
	}
	release()
	if err := <-schedDone; err != nil {
		t.Fatalf("Lloyds RunScheduled: %v", err)
	}
	w.worker(srcLloyds).Wait()
	if got := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = $1`, srcLloyds); got != lloydsRunsBefore+1 {
		t.Fatalf("Lloyds runs after POST during scheduled: %d, want %d", got, lloydsRunsBefore+1)
	}

	// Once the previous run has finished, another Sync now starts a new run.
	monzoRunsBefore = w.queryInt(`SELECT count(*) FROM sync.run WHERE source = 'monzo'`)
	if resp := w.send(http.MethodPost, "/sync/monzo", ownerEmail, "same-origin"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("subsequent POST /sync/monzo: %d, want 303", resp.StatusCode)
	}
	w.world.worker.Wait()
	if got := w.queryInt(`SELECT count(*) FROM sync.run WHERE source = 'monzo'`); got != monzoRunsBefore+1 {
		t.Fatalf("Monzo runs after subsequent POST: %d, want %d", got, monzoRunsBefore+1)
	}
	if got := w.queryText(`SELECT outcome FROM sync.run WHERE source = 'monzo' ORDER BY id DESC LIMIT 1`); got != "ok" {
		t.Fatalf("subsequent Monzo sync outcome = %q, want ok", got)
	}

	if code := stopServer(); code != app.ExitOK {
		t.Fatalf("serve exit %d: %s", code, w.stderr.String())
	}
}

// AC5: at the daily TrueLayer provider cap (4 calls/day per endpoint), an on-demand Sync now run
// makes no bank call, ends partial with rate_limited, and leaves the consent active.
func TestSyncNowTrueLayerAtDailyCapEndsPartialRateLimited(t *testing.T) {
	super := testpg.Migrated(t, ledger.NormaliserRev)
	mfake := monzotest.New(monzotest.WithClock(time.Now))
	msrv := mfake.Start()
	t.Cleanup(msrv.Close)

	tfake := truelayertest.New(truelayertest.WithClock(time.Now))
	tfake.AddAccount(truelayer.ConnLloyds, truelayertest.Account{ID: lloydsJointID, Type: "TRANSACTION",
		DisplayName: "Joint", SortCode: "11-22-33", Number: "12345678", Opening: 50000})
	tfake.AddTransaction(truelayer.ConnLloyds, lloydsJointID, truelayertest.Transaction{
		Date: civilDate(2024, 8, 22), Amount: -1230, Description: "MADE UP SHOP",
	})
	tsrv := httptest.NewServer(tfake)
	t.Cleanup(tsrv.Close)

	cfg := tlEnv(t, super, msrv.URL, tsrv.URL)
	w := &tlWorld{
		world: &world{
			t: t, super: super, cfg: cfg, fake: mfake, stderr: &syncBuffer{},
			client: &http.Client{
				Timeout:       30 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			},
		},
		tl: tfake, workers: map[string]*truelayer.Worker{},
	}

	listening := make(chan net.Addr, 1)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- app.Serve(ctx, app.Env{Cfg: cfg, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: w.stderr, Now: time.Now},
			&app.Hooks{
				NoSchedule: true,
				Listening:  func(a net.Addr) { listening <- a },
				TrueLayerWorker: func(tw *truelayer.Worker) {
					w.mu.Lock()
					w.workers[tw.Source()] = tw
					w.mu.Unlock()
				},
			})
	}()
	stopped := false
	stopServer := func() int {
		if stopped {
			return -1
		}
		stopped = true
		stop()
		select {
		case code := <-done:
			return code
		case <-time.After(60 * time.Second):
			t.Fatal("serve did not stop")
			return -1
		}
	}
	t.Cleanup(func() { stopServer() })

	select {
	case a := <-listening:
		w.addr = a.String()
	case code := <-done:
		t.Fatalf("serve exited %d before listening: %s", code, w.stderr.String())
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not start listening")
	}

	// Connect spends 1 of the 4 daily calls per endpoint (/me, /accounts, etc.).
	lloydsLink := w.connectLink("/connect/truelayer/ob-lloyds")
	code, state, err := tfake.Authorise(lloydsLink.String())
	if err != nil {
		t.Fatal(err)
	}
	if resp := w.get("/callback/truelayer?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), false); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Lloyds callback: %d", resp.StatusCode)
	}
	w.worker(srcLloyds).Wait()

	// Three on-demand syncs spend calls 2, 3 and 4, all ending ok.
	for i := range 3 {
		if resp := w.send(http.MethodPost, "/sync/truelayer/ob-lloyds", ownerEmail, "same-origin"); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("sync %d POST: %d, want 303", i+1, resp.StatusCode)
		}
		w.worker(srcLloyds).Wait()
		if got := w.queryText(`SELECT outcome FROM sync.run WHERE source = $1 ORDER BY id DESC LIMIT 1`, srcLloyds); got != "ok" {
			t.Fatalf("sync %d outcome = %q, want ok", i+1, got)
		}
	}

	// Fifth run of the day (4th sync after connect) hits the daily provider cap: no bank request,
	// run ends partial with rate_limited, and consent stays active.
	reqsBefore := len(tfake.Requests())
	if resp := w.send(http.MethodPost, "/sync/truelayer/ob-lloyds", ownerEmail, "same-origin"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("fifth run POST: %d, want 303", resp.StatusCode)
	}
	w.worker(srcLloyds).Wait()

	if n := len(tfake.Requests()) - reqsBefore; n != 0 {
		t.Fatalf("on-demand sync at daily cap made %d bank requests, want 0", n)
	}
	if got := w.queryText(`SELECT outcome || '/' || coalesce(error_category, '') FROM sync.run WHERE source = $1 AND kind = 'sync' ORDER BY id DESC LIMIT 1`, srcLloyds); got != "partial/rate_limited" {
		t.Fatalf("sync at daily cap ended %q, want partial/rate_limited", got)
	}
	if got := consentAt(super, srcLloyds); got != "active/" {
		t.Fatalf("consent after daily cap = %q, want active/", got)
	}

	if code := stopServer(); code != app.ExitOK {
		t.Fatalf("serve exit %d: %s", code, w.stderr.String())
	}
}
