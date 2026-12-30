// Package capture loads capture directories into raw.
//
// A capture directory is what a one-off download script wrote: index.jsonl (one JSON object per
// HTTP response), bodies/ (the exact response bytes) and run.json (which fetches finished). Load
// validates every directory before it writes anything, then writes the responses with their
// original fetch times in an order that lets the balance check see the complete transaction set:
// account lists first, then transaction pages grouped into fetches. Balances follow their own
// listings and complete refetches of their period, but precede later periods and later partial
// listings. Each directory has its own run, so balance readings and completion match within it.
//
// Nothing from an index or a body reaches an error message: errors name the directory, the line
// and the kind of problem only.
package capture

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/semconv"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/telemetry"
)

const (
	sourceMonzo = "monzo"
	runKind     = "capture"

	endpointAccounts     = "/accounts"
	endpointTransactions = "/transactions"
)

// Projector normalises the raw rows written so far. ledger's CatchUp satisfies it.
type Projector interface {
	CatchUp(ctx context.Context, q store.DBTX, schema string) (ledger.Stats, error)
}

// Result says what one Load did.
type Result struct {
	Directories      int
	ResponsesRead    int // index lines read, across all directories
	ResponsesLoaded  int // responses written to raw
	ResponsesSkipped int // responses already stored
	FetchesCompleted int // raw.fetch_complete rows written
	Projection       ledger.Stats
}

// indexEntry is one line of index.jsonl. Unknown fields are ignored.
type indexEntry struct {
	Seq          int             `json:"seq"`
	Source       string          `json:"source"`
	Endpoint     string          `json:"endpoint"`
	Params       json.RawMessage `json:"params"`
	Status       int             `json:"status"`
	ContentType  string          `json:"content_type"`
	FetchedAt    string          `json:"fetched_at"`
	SHA256       string          `json:"sha256"`
	BodyFile     string          `json:"body_file"`
	WindowSince  string          `json:"window_since"`
	WindowBefore string          `json:"window_before"`
}

type runFile struct {
	Ranges []struct {
		AccountID string `json:"account_id"`
		Since     string `json:"since"`
		Before    string `json:"before"`
		Complete  bool   `json:"complete"`
	} `json:"ranges"`
}

// response is a validated index entry with its body.
type response struct {
	dir       int // position of its directory in the dirs argument
	endpoint  string
	params    json.RawMessage
	status    int
	ctype     string
	fetchedAt time.Time
	body      []byte
	sum       []byte
	seq       int // the index's own seq, a tie-breaker
	// page marks a page of a transactions fetch: a /transactions response that carries its
	// window. A /transactions response without one is a probe and is stored like any other.
	page bool
	// account is the account the request named (account_id, or current_account_id for pots), or
	// empty. A response that names an account is stored under a fetch of that account, which is
	// how the projection finds an account's earlier balance reading in the same run.
	account       string
	since, before time.Time // pages only
}

// fetchKey identifies one transactions fetch: the pages of one (account, window) in one directory.
type fetchKey struct {
	dir           int
	account       string
	since, before int64 // UnixNano
}

type balanceEvidence struct {
	fresh   bool
	fetchID int64 // non-zero only when all readings belong to one held fetch
}

type fetchGroup struct {
	key      fetchKey
	pages    []*response
	complete bool
}

// Load writes the capture directories dirs to raw and then calls proj.CatchUp once.
//
// Every directory is read and checked before anything is written; a problem fails the whole load
// with an error that names the directory, the index line and the kind of problem. The writes
// happen in one transaction under the writer lock, so a failure leaves raw as it was. A response
// already stored (same endpoint, fetch time and body hash) is skipped, so loading the same
// directories twice loads once. now supplies the run's start and finish times.
//
// tr makes a capture.directory span for each directory read and a capture.fetch span for each
// transactions fetch written, each with the number of responses it covers; nil makes none.
func Load(ctx context.Context, st *store.Store, proj Projector, dirs []string, now func() time.Time, tr trace.Tracer) (Result, error) {
	if len(dirs) == 0 {
		return Result{}, errors.New("capture: no directories given")
	}
	if tr == nil {
		tr = tracenoop.NewTracerProvider().Tracer(semconv.ServiceName)
	}
	var all []*response
	complete := make(map[fetchKey]bool)
	for i, dir := range dirs {
		_, span := tr.Start(ctx, semconv.SpanCaptureDirectory, trace.WithSpanKind(trace.SpanKindInternal))
		rs, done, err := readDir(dir, i)
		endBatch(span, len(rs), err)
		if err != nil {
			return Result{}, err
		}
		all = append(all, rs...)
		for k, finished := range done {
			complete[k] = finished
		}
	}
	res := Result{Directories: len(dirs), ResponsesRead: len(all)}

	err := st.HoldWriterLock(ctx, store.HolderCapture, func(ctx context.Context, conn *pgx.Conn) error {
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			return write(ctx, tx, tr, all, complete, now, &res)
		})
		if err != nil {
			return err
		}
		stats, err := proj.CatchUp(ctx, conn, store.SchemaCore)
		if err != nil {
			return fmt.Errorf("capture: project loaded responses: %w", err)
		}
		res.Projection = stats
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return res, nil
}

// endBatch ends the span of a batch step with the number of responses it covered. A failure marks
// the span with a fixed category, never the error: its text names a directory and a line.
func endBatch(span trace.Span, count int, err error) {
	span.SetAttributes(attribute.Int(semconv.SpanCount, count))
	if err != nil {
		telemetry.Fail(span, "error")
	}
	span.End()
}

// balanceWindow returns the position after the reading's own listings and the
// exclusive end of their combined period, capped at the reading itself.
func balanceWindow(order []*fetchGroup, r *response) (last int, end int64) {
	for i, g := range order {
		if g.key.dir == r.dir && g.key.account == r.account {
			if last == 0 || g.key.before > end {
				end = g.key.before
			}
			last = i + 1
		}
	}
	if last == 0 || end > r.fetchedAt.UnixNano() {
		end = r.fetchedAt.UnixNano()
	}
	return last, end
}

// orderRefetches brings complete repairs of the earlier period ahead of wholly
// later listings. Keep fetches intact and in fetch order within each period.
// Never move a repair across a partial listing or an overlapping window.
func orderRefetches(order []*fetchGroup, r *response) {
	last, end := balanceWindow(order, r)
	later := -1
	for i := last; i < len(order); i++ {
		g := order[i]
		if g.key.account != r.account || !g.pages[0].fetchedAt.After(r.fetchedAt) {
			continue
		}
		if !g.complete {
			return
		}
		if g.key.since >= end {
			if later == -1 {
				later = i
			}
		} else if later != -1 {
			if g.key.before > end {
				return
			}
			copy(order[later+1:i+1], order[later:i])
			order[later] = g
			later++
		}
	}
}

// write stores every response in the order the balance check needs.
func write(ctx context.Context, q store.DBTX, tr trace.Tracer, all []*response, complete map[fetchKey]bool, now func() time.Time, res *Result) error {
	// A run ties each account's balances to its transaction fetches in the same directory.
	type directoryRun struct {
		id     int64
		result Result
	}
	runs := make([]directoryRun, res.Directories)
	var accounts, others []*response
	groups := make(map[fetchKey]*fetchGroup)
	var order []*fetchGroup
	for _, r := range all {
		runs[r.dir].result.ResponsesRead++
		switch {
		case r.endpoint == endpointAccounts:
			accounts = append(accounts, r)
		case r.page:
			k := fetchKey{r.dir, r.account, r.since.UnixNano(), r.before.UnixNano()}
			g := groups[k]
			if g == nil {
				g = &fetchGroup{key: k, complete: complete[k]}
				groups[k] = g
				order = append(order, g)
			}
			g.pages = append(g.pages, r)
		default:
			others = append(others, r)
		}
	}
	byTime := func(a, b *response) int {
		if c := a.fetchedAt.Compare(b.fetchedAt); c != 0 {
			return c
		}
		if a.dir != b.dir {
			return a.dir - b.dir
		}
		return a.seq - b.seq
	}
	slices.SortStableFunc(accounts, byTime)
	slices.SortStableFunc(others, byTime)
	for _, g := range order {
		slices.SortStableFunc(g.pages, byTime)
	}
	slices.SortStableFunc(order, func(a, b *fetchGroup) int { return byTime(a.pages[0], b.pages[0]) })

	// The meta fetch of a directory starts at its earliest non-transaction response.
	metaStart := make(map[int]time.Time)
	for _, r := range slices.Concat(accounts, others) {
		if t, ok := metaStart[r.dir]; !ok || r.fetchedAt.Before(t) {
			metaStart[r.dir] = r.fetchedAt
		}
	}

	startedAt := now()
	for i := range runs {
		id, err := store.StartRun(ctx, q, sourceMonzo, runKind, startedAt)
		if err != nil {
			return err
		}
		runs[i].id = id
	}
	// One meta fetch per directory for responses that name no account, and one per directory and
	// account for those that do.
	type metaKey struct {
		dir     int
		account string
	}
	metaFetch := make(map[metaKey]int64)
	storeMeta := func(r *response) error {
		run := &runs[r.dir]
		skip, err := exists(ctx, q, r)
		if err != nil {
			return err
		}
		if skip {
			run.result.ResponsesSkipped++
			return nil
		}
		k := metaKey{r.dir, r.account}
		id, ok := metaFetch[k]
		if !ok {
			f := store.Fetch{Source: sourceMonzo, Kind: store.FetchKindCaptureMeta, RunID: run.id, StartedAt: metaStart[r.dir]}
			if r.account != "" {
				f.AccountKey = &r.account
			}
			id, err = store.InsertFetch(ctx, q, f)
			if err != nil {
				return err
			}
			metaFetch[k] = id
		}
		return insert(ctx, q, id, r, &run.result)
	}

	for _, r := range accounts {
		if err := storeMeta(r); err != nil {
			return err
		}
	}
	// A fresh balance needs its own incomplete listing even if no page is new. On a
	// reload, the held readings identify the original run, not merely the same window.
	balances := make(map[metaKey]balanceEvidence)
	for _, r := range others {
		if r.endpoint != "/balance" || r.account == "" {
			continue
		}
		ids, err := store.APIResponseFetchIDs(ctx, q, r.endpoint, r.params, r.fetchedAt, r.sum)
		if err != nil {
			return err
		}
		k := metaKey{r.dir, r.account}
		b, seen := balances[k]
		b.fresh = b.fresh || len(ids) == 0
		if len(ids) == 1 && (!seen || b.fetchID == ids[0]) {
			b.fetchID = ids[0]
		} else {
			b.fetchID = 0
		}
		balances[k] = b
	}
	for k, finished := range complete {
		if finished || groups[k] != nil {
			continue
		}
		if balances[metaKey{k.dir, k.account}].fresh {
			start, end := time.Unix(0, k.since), time.Unix(0, k.before)
			if _, err := store.InsertFetch(ctx, q, store.Fetch{Source: sourceMonzo, Kind: store.FetchKindCapture,
				AccountKey: &k.account, PeriodStart: &start, PeriodEnd: &end, RunID: runs[k.dir].id, StartedAt: metaStart[k.dir]}); err != nil {
				return err
			}
		}
	}
	// Place corrections before later periods first. Moving a fetch can change
	// the last listing of its own directory, so place readings only afterwards.
	for _, r := range others {
		if r.endpoint == "/balance" {
			orderRefetches(order, r)
		}
	}
	// A newer reading can have an earlier cutoff after a refetch moves.
	// Bring older readings forward to that cutoff, never before their own
	// listings. Delaying the newer check instead could include a later period.
	positions := make([]int, len(others))
	next := make(map[string]int)
	for j, r := range slices.Backward(others) {
		position := len(order)
		if r.endpoint == "/balance" {
			last, end := balanceWindow(order, r)
			if limit, ok := next[r.account]; ok {
				position = max(last, limit)
			}
			for i := last; i < position; i++ {
				g := order[i]
				if g.key.account != r.account || !g.pages[0].fetchedAt.After(r.fetchedAt) {
					continue
				}
				if !g.complete || g.key.since >= end {
					position = i
					break
				}
			}
			next[r.account] = position
		}
		positions[j] = position
	}
	// If an older reading needed a later listing of its own, keep subsequent
	// readings behind it. Within each slot others is already in fetch order.
	before := make([][]*response, len(order)+1)
	previous := make(map[string]int)
	for j, r := range others {
		position := positions[j]
		if r.endpoint == "/balance" {
			position = max(position, previous[r.account])
			previous[r.account] = position
		}
		before[position] = append(before[position], r)
	}
	for i, responses := range before {
		for _, r := range responses {
			if err := storeMeta(r); err != nil {
				return err
			}
		}
		if i == len(order) {
			break
		}
		g := order[i]
		fctx, span := tr.Start(ctx, semconv.SpanCaptureFetch, trace.WithSpanKind(trace.SpanKindInternal))
		run := &runs[g.key.dir]
		balance := balances[metaKey{g.key.dir, g.key.account}]
		err := writeFetch(fctx, q, run.id, g, balance, &run.result)
		endBatch(span, len(g.pages), err)
		if err != nil {
			return err
		}
	}
	finishedAt := now()
	for _, run := range runs {
		r := run.result
		if err := store.FinishRun(ctx, q, run.id, store.RunResult{
			FinishedAt: finishedAt, Outcome: "ok", Requests: r.ResponsesRead, RowsSeen: r.ResponsesLoaded,
		}); err != nil {
			return err
		}
		res.ResponsesLoaded += r.ResponsesLoaded
		res.ResponsesSkipped += r.ResponsesSkipped
		res.FetchesCompleted += r.FetchesCompleted
	}
	return nil
}

// writeFetch stores one transactions fetch and, when the capture finished it, its completion row
// straight after the last page. Held balances let us extend their own unfinished listing.
//
// A fetch with only some pages stored already (a capture loaded while it was still running, then
// loaded again once finished) without a matching balance is stored again whole: a completion row
// speaks for every page of its fetch, so the fetch it completes must hold them all. The pages
// stored twice are harmless to the projection, which sees the same transactions again.
//
// A fetch whose pages are all stored already, and which the capture now marks complete, gets its
// completion row on the fetch that holds exactly those pages, unless that fetch has one.
func writeFetch(ctx context.Context, q store.DBTX, runID int64, g *fetchGroup, balance balanceEvidence, res *Result) error {
	first, last := g.pages[0], g.pages[len(g.pages)-1]
	var fetchID int64
	var err error
	if balance.fetchID != 0 {
		fetchID, err = store.OpenCaptureFetch(ctx, q, balance.fetchID, first.since, first.before)
		if err != nil {
			return err
		}
	}
	held, prefix := 0, 0
	for i, r := range g.pages {
		ids, err := store.APIResponseFetchIDs(ctx, q, r.endpoint, r.params, r.fetchedAt, r.sum)
		if err != nil {
			return err
		}
		if len(ids) != 0 {
			held++
		}
		if i == prefix && slices.Contains(ids, fetchID) {
			prefix++
		}
	}
	if fetchID != 0 {
		n, err := store.CountAPIResponses(ctx, q, fetchID)
		if err != nil {
			return err
		}
		if n != prefix {
			// A different set of pages cannot complete this listing.
			fetchID, prefix = 0, 0
		}
	}
	pages := g.pages[prefix:]
	if held == len(g.pages) && !g.complete && balance.fresh {
		// Keep a period marker in the new run without copying held pages.
		pages = nil
	} else if held == len(g.pages) && (fetchID == 0 || !g.complete) {
		done, err := completeHeldFetch(ctx, q, g, res)
		if err != nil {
			return err
		}
		if done {
			res.ResponsesSkipped += held
			return nil
		}
	}
	if fetchID == 0 {
		fetchID, err = store.InsertFetch(ctx, q, store.Fetch{
			Source: sourceMonzo, Kind: store.FetchKindCapture, AccountKey: &first.account,
			PeriodStart: &first.since, PeriodEnd: &first.before, RunID: runID, StartedAt: first.fetchedAt,
		})
		if err != nil {
			return err
		}
	}
	res.ResponsesSkipped += len(g.pages) - len(pages)
	for _, r := range pages {
		if err := insert(ctx, q, fetchID, r, res); err != nil {
			return err
		}
	}
	if g.complete {
		if _, err := store.InsertFetchComplete(ctx, q, store.FetchComplete{
			FetchID: fetchID, CompletedAt: last.fetchedAt, Pages: len(g.pages),
		}); err != nil {
			return err
		}
		res.FetchesCompleted++
	}
	return nil
}

// completeHeldFetch handles a fetch whose pages are all stored already. Without a completion in
// the capture there is nothing to write. With one, the completion row goes on the stored fetch
// that holds exactly these pages for this account and period, once: when such a fetch already has
// a completion row nothing is written. It reports false when no stored fetch holds exactly these
// pages (they are spread over several), so that the caller stores the fetch whole, as it does for
// a partly held one.
func completeHeldFetch(ctx context.Context, q store.DBTX, g *fetchGroup, res *Result) (bool, error) {
	if !g.complete {
		return true, nil
	}
	first, last := g.pages[0], g.pages[len(g.pages)-1]
	var candidates []int64
	for i, r := range g.pages {
		ids, err := store.APIResponseFetchIDs(ctx, q, r.endpoint, r.params, r.fetchedAt, r.sum)
		if err != nil {
			return false, err
		}
		if i == 0 {
			candidates = ids
		} else {
			candidates = slices.DeleteFunc(candidates, func(id int64) bool { return !slices.Contains(ids, id) })
		}
	}
	var holder int64
	for _, id := range candidates {
		n, err := store.CountAPIResponses(ctx, q, id)
		if err != nil {
			return false, err
		}
		f, err := store.GetFetch(ctx, q, id)
		if err != nil {
			return false, err
		}
		if n != len(g.pages) || f.Kind != store.FetchKindCapture || f.AccountKey == nil || *f.AccountKey != first.account ||
			f.PeriodStart == nil || !f.PeriodStart.Equal(first.since) || f.PeriodEnd == nil || !f.PeriodEnd.Equal(first.before) {
			continue
		}
		completed, err := store.FetchCompleted(ctx, q, id)
		if err != nil {
			return false, err
		}
		if completed {
			return true, nil
		}
		if holder == 0 {
			holder = id
		}
	}
	if holder == 0 {
		return false, nil
	}
	if _, err := store.InsertFetchComplete(ctx, q, store.FetchComplete{
		FetchID: holder, CompletedAt: last.fetchedAt, Pages: len(g.pages),
	}); err != nil {
		return false, err
	}
	res.FetchesCompleted++
	return true, nil
}

func exists(ctx context.Context, q store.DBTX, r *response) (bool, error) {
	return store.APIResponseExists(ctx, q, r.endpoint, r.params, r.fetchedAt, r.sum)
}

func insert(ctx context.Context, q store.DBTX, fetchID int64, r *response, res *Result) error {
	_, err := store.InsertAPIResponse(ctx, q, store.APIResponse{
		FetchID: fetchID, Source: sourceMonzo, Endpoint: r.endpoint, Params: r.params, Status: r.status,
		ContentType: r.ctype, FetchedAt: r.fetchedAt, Body: r.body,
	})
	if err != nil {
		return err
	}
	res.ResponsesLoaded++
	return nil
}

// readDir reads and validates one capture directory, including unfinished ranges.
func readDir(dir string, pos int) ([]*response, map[fetchKey]bool, error) {
	fail := func(line int, problem string) error {
		if line > 0 {
			return fmt.Errorf("capture: %s: index.jsonl line %d: %s", dir, line, problem)
		}
		return fmt.Errorf("capture: %s: %s", dir, problem)
	}

	complete, err := readRun(dir, pos)
	if err != nil {
		return nil, nil, err
	}

	f, err := os.Open(filepath.Join(dir, "index.jsonl"))
	if err != nil {
		return nil, nil, fail(0, "index.jsonl cannot be opened")
	}
	defer func() { _ = f.Close() }()

	var out []*response
	rd := bufio.NewReader(f)
	for line := 1; ; line++ {
		raw, rerr := rd.ReadBytes('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, nil, fail(line, "unreadable")
		}
		if raw = bytes.TrimSpace(raw); len(raw) > 0 {
			r, err := parseEntry(dir, pos, line, raw)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, r)
		}
		if rerr != nil {
			break
		}
	}
	return out, complete, nil
}

func parseEntry(dir string, pos, line int, raw []byte) (*response, error) {
	fail := func(problem string) error {
		return fmt.Errorf("capture: %s: index.jsonl line %d: %s", dir, line, problem)
	}
	var e indexEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, fail("not a valid index entry")
	}
	if e.Source != sourceMonzo {
		return nil, fail("unexpected source")
	}
	if e.Endpoint == "" {
		return nil, fail("missing endpoint")
	}
	at, err := time.Parse(time.RFC3339Nano, e.FetchedAt)
	if err != nil {
		return nil, fail("fetched_at is not a valid time")
	}
	want, err := hex.DecodeString(e.SHA256)
	if err != nil || len(want) != sha256.Size {
		return nil, fail("sha256 is not a valid hash")
	}
	params := e.Params
	var obj map[string]any
	if len(params) == 0 || string(params) == "null" {
		params = json.RawMessage(`{}`)
	} else if err := json.Unmarshal(params, &obj); err != nil {
		return nil, fail("params is not an object")
	}
	if !filepath.IsLocal(e.BodyFile) || strings.ContainsAny(e.BodyFile, `/\`) {
		return nil, fail("body_file is not a plain file name")
	}
	body, err := os.ReadFile(filepath.Join(dir, "bodies", e.BodyFile))
	if err != nil {
		return nil, fail("body file is missing or unreadable")
	}
	if got := sha256.Sum256(body); !bytes.Equal(got[:], want) {
		return nil, fail("body hash does not match the index")
	}
	r := &response{dir: pos, endpoint: e.Endpoint, params: params, status: e.Status,
		ctype: e.ContentType, fetchedAt: at, body: body, sum: want, seq: e.Seq}
	if r.account, _ = obj["account_id"].(string); r.account == "" {
		r.account, _ = obj["current_account_id"].(string)
	}
	if e.Endpoint == endpointTransactions && (e.WindowSince != "" || e.WindowBefore != "") {
		r.page = true
		if r.account == "" {
			return nil, fail("transaction page has no account_id")
		}
		if r.since, err = time.Parse(time.RFC3339Nano, e.WindowSince); err != nil {
			return nil, fail("window_since is not a valid time")
		}
		if r.before, err = time.Parse(time.RFC3339Nano, e.WindowBefore); err != nil {
			return nil, fail("window_before is not a valid time")
		}
	}
	return r, nil
}

// readRun reads run.json and returns the completion state of each range.
func readRun(dir string, pos int) (map[fetchKey]bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		return nil, fmt.Errorf("capture: %s: run.json is missing or unreadable", dir)
	}
	var rf runFile
	if err := json.Unmarshal(data, &rf); err != nil {
		return nil, fmt.Errorf("capture: %s: run.json is not valid", dir)
	}
	done := make(map[fetchKey]bool)
	for i, rg := range rf.Ranges {
		since, err1 := time.Parse(time.RFC3339Nano, rg.Since)
		before, err2 := time.Parse(time.RFC3339Nano, rg.Before)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("capture: %s: run.json range %d has an invalid time", dir, i+1)
		}
		done[fetchKey{pos, rg.AccountID, since.UnixNano(), before.UnixNano()}] = rg.Complete
	}
	return done, nil
}
