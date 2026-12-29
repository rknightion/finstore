package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/jackc/pgx/v5"
)

// RawKind names the raw table a RawRow came from.
type RawKind string

// The five raw tables.
const (
	RawFetch         RawKind = "fetch"
	RawAPIResponse   RawKind = "api_response"
	RawFetchComplete RawKind = "fetch_complete"
	RawImportFile    RawKind = "import_file"
	RawOperatorEntry RawKind = "operator_entry"
)

// Fetch kinds for transaction pages and other responses in a capture directory.
const (
	FetchKindCapture     = "capture"
	FetchKindCaptureMeta = "capture_meta"
)

// Fetch is a raw.fetch row: one fetch from a source, written when it starts.
type Fetch struct {
	ID          int64 // from raw.seq; ignored on insert
	Source      string
	Kind        string     // backfill | hourly | nightly | capture | capture_meta | meta
	AccountKey  *string    // the source's account id; nil for an account-list fetch
	PeriodStart *time.Time // the period asked for; nil when the fetch has none
	PeriodEnd   *time.Time
	RunID       int64
	StartedAt   time.Time
}

// APIResponse is a raw.api_response row: one response from a bank data endpoint, byte for byte.
type APIResponse struct {
	Seq         int64 // ignored on insert
	FetchID     int64
	Source      string
	Endpoint    string
	Params      json.RawMessage // nil is stored as {}
	Status      int
	ContentType string
	FetchedAt   time.Time
	Body        []byte
	BodySHA256  []byte // computed by InsertAPIResponse; ignored on insert
}

// FetchComplete is a raw.fetch_complete row: the fetch received every page.
type FetchComplete struct {
	Seq         int64 // ignored on insert
	FetchID     int64
	CompletedAt time.Time
	Pages       int
}

// ImportFile is a raw.import_file row: one imported statement file.
type ImportFile struct {
	Seq         int64 // ignored on insert
	AccountSlug string
	Format      string // halifax-pdf | manual-csv
	FileName    string
	SHA256      []byte // computed by InsertImportFile; ignored on insert
	SizeBytes   int    // computed by InsertImportFile; ignored on insert
	ImportedAt  time.Time
	Body        []byte
}

// OperatorEntry is a raw.operator_entry row: one fact entered by command.
type OperatorEntry struct {
	Seq       int64 // ignored on insert
	Kind      string
	Payload   json.RawMessage
	EnteredAt time.Time
}

// RawRow is one row of any raw table, as RawRowsAfter yields it. Kind says which one field is set.
type RawRow struct {
	Seq           int64 // the row's key from raw.seq (raw.fetch.id for a fetch)
	Kind          RawKind
	Fetch         *Fetch
	APIResponse   *APIResponse
	FetchComplete *FetchComplete
	ImportFile    *ImportFile
	OperatorEntry *OperatorEntry
}

// InsertFetch inserts f and returns its id.
func InsertFetch(ctx context.Context, q DBTX, f Fetch) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO raw.fetch (source, kind, account_key, period_start, period_end, run_id, started_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		f.Source, f.Kind, f.AccountKey, f.PeriodStart, f.PeriodEnd, f.RunID, f.StartedAt).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("store: insert fetch: %w", err)
	}
	return id, nil
}

// InsertAPIResponse stores r with the SHA-256 of its body and returns its seq.
func InsertAPIResponse(ctx context.Context, q DBTX, r APIResponse) (int64, error) {
	sum := sha256.Sum256(r.Body)
	params := r.Params
	if params == nil {
		params = json.RawMessage(`{}`)
	}
	body := r.Body
	if body == nil {
		body = []byte{}
	}
	var seq int64
	err := q.QueryRow(ctx, `INSERT INTO raw.api_response
		(fetch_id, source, endpoint, params, status, content_type, fetched_at, body, body_sha256)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING seq`,
		r.FetchID, r.Source, r.Endpoint, string(params), r.Status, r.ContentType, r.FetchedAt, body, sum[:]).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("store: insert api response: %w", err)
	}
	return seq, nil
}

// InsertFetchComplete records that a fetch received every page and returns the row's seq.
func InsertFetchComplete(ctx context.Context, q DBTX, c FetchComplete) (int64, error) {
	var seq int64
	err := q.QueryRow(ctx, `INSERT INTO raw.fetch_complete (fetch_id, completed_at, pages)
		VALUES ($1, $2, $3) RETURNING seq`, c.FetchID, c.CompletedAt, c.Pages).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("store: insert fetch complete: %w", err)
	}
	return seq, nil
}

// InsertImportFile stores f with its SHA-256 and size. When the same bytes were already imported
// for the same account in the same format it stores nothing and returns the existing row's seq
// with existed true. The same bytes under another format are a new row.
func InsertImportFile(ctx context.Context, q DBTX, f ImportFile) (seq int64, existed bool, err error) {
	sum := sha256.Sum256(f.Body)
	body := f.Body
	if body == nil {
		body = []byte{}
	}
	err = q.QueryRow(ctx, `INSERT INTO raw.import_file
		(account_slug, format, file_name, sha256, size_bytes, imported_at, body)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (account_slug, format, sha256) DO NOTHING RETURNING seq`,
		f.AccountSlug, f.Format, f.FileName, sum[:], len(body), f.ImportedAt, body).Scan(&seq)
	if err == nil {
		return seq, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, fmt.Errorf("store: insert import file: %w", err)
	}
	if err := q.QueryRow(ctx, `SELECT seq FROM raw.import_file WHERE account_slug = $1 AND format = $2 AND sha256 = $3`,
		f.AccountSlug, f.Format, sum[:]).Scan(&seq); err != nil {
		return 0, false, fmt.Errorf("store: find existing import file: %w", err)
	}
	return seq, true, nil
}

// OperatorEntriesBefore returns the operator entries of kind whose payload names slug (its
// "slug" field) and whose seq is below beforeSeq, newest first. The projection reads only rows
// before the one it is applying, so replay sees what the live path saw.
func OperatorEntriesBefore(ctx context.Context, q DBTX, kind, slug string, beforeSeq int64) ([]OperatorEntry, error) {
	rows, err := q.Query(ctx, `SELECT seq, kind, payload, entered_at FROM raw.operator_entry
		WHERE kind = $1 AND payload->>'slug' = $2 AND seq < $3 ORDER BY seq DESC`, kind, slug, beforeSeq)
	if err != nil {
		return nil, fmt.Errorf("store: operator entries: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (OperatorEntry, error) {
		var e OperatorEntry
		var payload []byte
		err := r.Scan(&e.Seq, &e.Kind, &payload, &e.EnteredAt)
		e.Payload = payload
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: operator entries: %w", err)
	}
	return out, nil
}

// InsertOperatorEntry stores e and returns its seq.
func InsertOperatorEntry(ctx context.Context, q DBTX, e OperatorEntry) (int64, error) {
	var seq int64
	err := q.QueryRow(ctx, `INSERT INTO raw.operator_entry (kind, payload, entered_at)
		VALUES ($1, $2, $3) RETURNING seq`, e.Kind, string(e.Payload), e.EnteredAt).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("store: insert operator entry: %w", err)
	}
	return seq, nil
}

// APIResponseExists reports whether a response with this endpoint, request parameters, fetch time
// and body SHA-256 is already stored, which makes loading a capture idempotent. params is
// compared as jsonb, so key order and spacing do not matter; nil means {}, as InsertAPIResponse
// stores it. The parameters keep apart two accounts' responses with the same bytes at the same
// instant.
func APIResponseExists(ctx context.Context, q DBTX, endpoint string, params json.RawMessage, fetchedAt time.Time, bodySHA256 []byte) (bool, error) {
	if params == nil {
		params = json.RawMessage(`{}`)
	}
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM raw.api_response
		WHERE endpoint = $1 AND fetched_at = $2 AND body_sha256 = $3 AND params = $4::jsonb)`,
		endpoint, fetchedAt, bodySHA256, string(params)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("store: look up api response: %w", err)
	}
	return ok, nil
}

// APIResponseFetchIDs returns the ids of the fetches that hold a response with this endpoint,
// request parameters, fetch time and body SHA-256 (see APIResponseExists), oldest first.
func APIResponseFetchIDs(ctx context.Context, q DBTX, endpoint string, params json.RawMessage, fetchedAt time.Time, bodySHA256 []byte) ([]int64, error) {
	if params == nil {
		params = json.RawMessage(`{}`)
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT fetch_id FROM raw.api_response
		WHERE endpoint = $1 AND fetched_at = $2 AND body_sha256 = $3 AND params = $4::jsonb
		ORDER BY fetch_id`, endpoint, fetchedAt, bodySHA256, string(params))
	if err != nil {
		return nil, fmt.Errorf("store: look up the fetches of an api response: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("store: look up the fetches of an api response: %w", err)
	}
	return ids, nil
}

// CountAPIResponses returns the number of responses the fetch with id holds.
func CountAPIResponses(ctx context.Context, q DBTX, fetchID int64) (int, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM raw.api_response WHERE fetch_id = $1`, fetchID).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count the responses of a fetch: %w", err)
	}
	return n, nil
}

// GetFetch returns the fetch with id, or ErrNotFound.
func GetFetch(ctx context.Context, q DBTX, id int64) (Fetch, error) {
	rows, err := q.Query(ctx, `SELECT `+fetchColumns+` FROM raw.fetch WHERE id = $1`, id)
	if err != nil {
		return Fetch{}, fmt.Errorf("store: get fetch: %w", err)
	}
	f, err := pgx.CollectExactlyOneRow(rows, scanFetch)
	if errors.Is(err, pgx.ErrNoRows) {
		return Fetch{}, ErrNotFound
	}
	if err != nil {
		return Fetch{}, fmt.Errorf("store: get fetch: %w", err)
	}
	return f, nil
}

// FetchCompleted reports whether the fetch with id has a raw.fetch_complete row.
func FetchCompleted(ctx context.Context, q DBTX, fetchID int64) (bool, error) {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM raw.fetch_complete WHERE fetch_id = $1)`, fetchID).Scan(&ok); err != nil {
		return false, fmt.Errorf("store: look up fetch completion: %w", err)
	}
	return ok, nil
}

// TransactionFetchIncomplete reports whether a balance reading lacks a completed listing. A
// period fetch must itself have completed. A period-less reading (such as a backfill or TrueLayer
// balance) looks at the transaction fetches of its own run and account instead. Both the fetch and
// its completion must precede the reading so replay does not use evidence the live check lacked.
func TransactionFetchIncomplete(ctx context.Context, q DBTX, balanceFetch Fetch, accountKey string, beforeSeq int64) (bool, error) {
	periodFetchID := int64(0)
	if balanceFetch.PeriodStart != nil && balanceFetch.PeriodEnd != nil {
		periodFetchID = balanceFetch.ID
	} else if balanceFetch.Kind == "meta" {
		// Legacy capture loads shared a run across directories, so their balances cannot be
		// linked to listings by run and account alone. New loads use capture_meta instead.
		return false, nil
	}
	// A full-history run must reach the start of the balance fetch. In old raw history a range
	// skipped after the deadline has no fetch row at all, including when none could be started.
	var incomplete bool
	err := q.QueryRow(ctx, `SELECT coalesce(bool_or(c.seq IS NULL), false)
		OR ($6 AND coalesce(max(f.period_end) < $7, true))
		FROM raw.fetch f LEFT JOIN raw.fetch_complete c ON c.fetch_id = f.id AND c.seq < $4
		WHERE f.run_id = $1 AND f.source = $2 AND f.account_key = $3 AND f.id < $4
		AND f.period_start IS NOT NULL AND f.period_end IS NOT NULL
		AND ($5::bigint = 0 OR f.id = $5)`, balanceFetch.RunID, balanceFetch.Source, accountKey, beforeSeq,
		periodFetchID, balanceFetch.Kind == "backfill", balanceFetch.StartedAt).Scan(&incomplete)
	if err != nil {
		return false, fmt.Errorf("store: check transaction fetch completion: %w", err)
	}
	return incomplete, nil
}

// APIResponsesForFetch returns every response of a fetch in seq order, bodies included.
func APIResponsesForFetch(ctx context.Context, q DBTX, fetchID int64) ([]APIResponse, error) {
	rows, err := q.Query(ctx, `SELECT `+apiResponseColumns+` FROM raw.api_response WHERE fetch_id = $1 ORDER BY seq`, fetchID)
	if err != nil {
		return nil, fmt.Errorf("store: responses for fetch: %w", err)
	}
	out, err := pgx.CollectRows(rows, scanAPIResponse)
	if err != nil {
		return nil, fmt.Errorf("store: responses for fetch: %w", err)
	}
	return out, nil
}

// OpenCaptureFetch finds the unfinished listing for a held capture balance and window.
// A zero id means the balance's original run has no such listing.
func OpenCaptureFetch(ctx context.Context, q DBTX, balanceID int64, start, end time.Time) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT f.id FROM raw.fetch b JOIN raw.fetch f
		ON f.run_id = b.run_id AND f.source = b.source AND f.account_key = b.account_key
		WHERE b.id = $1 AND b.kind = $2 AND f.kind = $3 AND f.period_start = $4 AND f.period_end = $5
		AND NOT EXISTS (SELECT FROM raw.fetch_complete c WHERE c.fetch_id = f.id)`,
		balanceID, FetchKindCaptureMeta, FetchKindCapture, start, end).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: find unfinished capture listing: %w", err)
	}
	return id, nil
}

// CaptureBalancesAfterFetch returns successful balance responses of the same capture directory
// and account that were recorded after the fetch began but before beforeSeq.
func CaptureBalancesAfterFetch(ctx context.Context, q DBTX, fetch Fetch, beforeSeq int64) ([]APIResponse, error) {
	rows, err := q.Query(ctx, `SELECT `+prefixed("r.", apiResponseColumnList)+`
		FROM raw.api_response r JOIN raw.fetch f ON f.id = r.fetch_id
		WHERE f.run_id = $1 AND f.source = $2 AND f.account_key = $3 AND f.kind = $4
		  AND r.source = $2 AND r.endpoint = '/balance' AND r.status BETWEEN 200 AND 299
		  AND r.seq > $5 AND r.seq < $6
		ORDER BY r.seq`, fetch.RunID, fetch.Source, fetch.AccountKey, FetchKindCaptureMeta, fetch.ID, beforeSeq)
	if err != nil {
		return nil, fmt.Errorf("store: look up held capture balances: %w", err)
	}
	out, err := pgx.CollectRows(rows, scanAPIResponse)
	if err != nil {
		return nil, fmt.Errorf("store: look up held capture balances: %w", err)
	}
	return out, nil
}

// CaptureBalanceHasInterveningTransactions reports whether the account's transaction set could
// have changed between a held balance and its late check. A resumed listing can add a page
// to the same run. Only pages fetched by the time of the reading can support that check.
// Both sequence bounds are exclusive so replay sees the same evidence as the original check.
func CaptureBalanceHasInterveningTransactions(ctx context.Context, q DBTX, balanceFetch Fetch, balance APIResponse, completionSeq int64) (bool, error) {
	var found bool
	err := q.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM raw.api_response r JOIN raw.fetch f ON f.id = r.fetch_id
		WHERE r.source = $1 AND (f.account_key = $2 OR f.account_key IS NULL)
		  AND r.seq > $4 AND r.seq < $5
		  AND (f.run_id <> $3 OR f.kind <> $6 OR r.fetched_at > $7)
		  AND r.endpoint = '/transactions' AND r.status BETWEEN 200 AND 299
		UNION ALL
		SELECT 1 FROM raw.fetch_complete c JOIN raw.fetch f ON f.id = c.fetch_id
		WHERE f.source = $1 AND f.account_key = $2 AND f.run_id <> $3
		  AND f.period_start IS NOT NULL AND f.period_end IS NOT NULL
		  AND c.seq > $4 AND c.seq < $5
	)`, balanceFetch.Source, balanceFetch.AccountKey, balanceFetch.RunID, balance.Seq, completionSeq, FetchKindCapture, balance.FetchedAt).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("store: check for transactions after a held capture balance: %w", err)
	}
	return found, nil
}

// PreviousResponseInRun returns the latest 2xx response before beforeSeq for endpoint whose fetch
// belongs to runID and names accountKey: the previous /balance reading of the same run for the
// Monzo check. A non-2xx attempt (such as a retried 429 or 5xx) is passed over. found is false
// when there is none.
func PreviousResponseInRun(ctx context.Context, q DBTX, runID int64, accountKey, endpoint string, beforeSeq int64) (r APIResponse, found bool, err error) {
	rows, err := q.Query(ctx, `SELECT `+prefixed("r.", apiResponseColumnList)+`
		FROM raw.api_response r JOIN raw.fetch f ON f.id = r.fetch_id
		WHERE f.run_id = $1 AND f.account_key = $2 AND r.endpoint = $3 AND r.seq < $4
		  AND r.status BETWEEN 200 AND 299
		ORDER BY r.seq DESC LIMIT 1`, runID, accountKey, endpoint, beforeSeq)
	if err != nil {
		return APIResponse{}, false, fmt.Errorf("store: previous response in run: %w", err)
	}
	r, err = pgx.CollectExactlyOneRow(rows, scanAPIResponse)
	if errors.Is(err, pgx.ErrNoRows) {
		return APIResponse{}, false, nil
	}
	if err != nil {
		return APIResponse{}, false, fmt.Errorf("store: previous response in run: %w", err)
	}
	return r, true, nil
}

// NewestSuccessfulResponseBody returns the body of the newest stored 2xx response of source to
// the templated endpoint, and false when there is none. A bank that answered with an error, or no
// whole response (status 0), is passed over.
func NewestSuccessfulResponseBody(ctx context.Context, q DBTX, source, endpoint string) ([]byte, bool, error) {
	var body []byte
	err := q.QueryRow(ctx, `SELECT body FROM raw.api_response
		WHERE source = $1 AND endpoint = $2 AND status BETWEEN 200 AND 299
		ORDER BY seq DESC LIMIT 1`, source, endpoint).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: newest successful response: %w", err)
	}
	return body, true, nil
}

// CountCallsToday counts the responses stored for source and the templated endpoint whose request
// named bankRef (params->>'bank_ref'; an empty bankRef counts the calls that named none, such as
// an account list) and that were fetched on day's calendar day in day's location. Every attempt
// is stored, a refused one (429) included, so this is the number of calls made that day.
func CountCallsToday(ctx context.Context, q DBTX, source, endpoint, bankRef string, day time.Time) (int, error) {
	y, m, d := day.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, day.Location())
	end := time.Date(y, m, d+1, 0, 0, 0, 0, day.Location())
	var ref *string
	if bankRef != "" {
		ref = &bankRef
	}
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM raw.api_response
		WHERE source = $1 AND endpoint = $2 AND params->>'bank_ref' IS NOT DISTINCT FROM $3::text
		  AND fetched_at >= $4 AND fetched_at < $5`, source, endpoint, ref, start, end).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count calls today: %w", err)
	}
	return n, nil
}

// MaxRawSeq returns the largest key in any raw table, or 0 when raw is empty.
func MaxRawSeq(ctx context.Context, q DBTX) (int64, error) {
	var seq int64
	err := q.QueryRow(ctx, `SELECT greatest(
		(SELECT coalesce(max(id), 0) FROM raw.fetch),
		(SELECT coalesce(max(seq), 0) FROM raw.api_response),
		(SELECT coalesce(max(seq), 0) FROM raw.fetch_complete),
		(SELECT coalesce(max(seq), 0) FROM raw.import_file),
		(SELECT coalesce(max(seq), 0) FROM raw.operator_entry))`).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("store: max raw seq: %w", err)
	}
	return seq, nil
}

// rawBatchSize bounds how many raw rows (and bodies) RawRowsAfter holds in memory at once.
const rawBatchSize = 100

// RawRowsAfter yields every row of the five raw tables with a key greater than after, in ascending
// key order. It reads in batches and holds no cursor open between yields, so the caller may write
// on the same q (the writer-lock transaction) while iterating. Iteration stops at the first error,
// which is yielded with a zero RawRow.
func RawRowsAfter(ctx context.Context, q DBTX, after int64) iter.Seq2[RawRow, error] {
	return func(yield func(RawRow, error) bool) {
		last := after
		for {
			batch, err := rawBatch(ctx, q, last)
			if err != nil {
				yield(RawRow{}, err)
				return
			}
			for _, r := range batch {
				if !yield(r, nil) {
					return
				}
				last = r.Seq
			}
			if len(batch) < rawBatchSize {
				return
			}
		}
	}
}

func rawBatch(ctx context.Context, q DBTX, after int64) ([]RawRow, error) {
	rows, err := q.Query(ctx, `SELECT seq, kind FROM (
		  (SELECT id AS seq, 'fetch' AS kind FROM raw.fetch WHERE id > $1 ORDER BY id LIMIT $2)
		  UNION ALL (SELECT seq, 'api_response' FROM raw.api_response WHERE seq > $1 ORDER BY seq LIMIT $2)
		  UNION ALL (SELECT seq, 'fetch_complete' FROM raw.fetch_complete WHERE seq > $1 ORDER BY seq LIMIT $2)
		  UNION ALL (SELECT seq, 'import_file' FROM raw.import_file WHERE seq > $1 ORDER BY seq LIMIT $2)
		  UNION ALL (SELECT seq, 'operator_entry' FROM raw.operator_entry WHERE seq > $1 ORDER BY seq LIMIT $2)
		) k ORDER BY seq LIMIT $2`, after, rawBatchSize)
	if err != nil {
		return nil, fmt.Errorf("store: list raw rows: %w", err)
	}
	type key struct {
		seq  int64
		kind RawKind
	}
	keys, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (key, error) {
		var k key
		err := r.Scan(&k.seq, &k.kind)
		return k, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: list raw rows: %w", err)
	}
	ids := make(map[RawKind][]int64)
	for _, k := range keys {
		ids[k.kind] = append(ids[k.kind], k.seq)
	}
	byKey := make(map[int64]RawRow, len(keys))
	if len(ids[RawFetch]) > 0 {
		rs, err := q.Query(ctx, `SELECT `+fetchColumns+` FROM raw.fetch WHERE id = ANY($1)`, ids[RawFetch])
		if err != nil {
			return nil, fmt.Errorf("store: read raw fetches: %w", err)
		}
		fs, err := pgx.CollectRows(rs, scanFetch)
		if err != nil {
			return nil, fmt.Errorf("store: read raw fetches: %w", err)
		}
		for i := range fs {
			byKey[fs[i].ID] = RawRow{Seq: fs[i].ID, Kind: RawFetch, Fetch: &fs[i]}
		}
	}
	if len(ids[RawAPIResponse]) > 0 {
		rs, err := q.Query(ctx, `SELECT `+apiResponseColumns+` FROM raw.api_response WHERE seq = ANY($1)`, ids[RawAPIResponse])
		if err != nil {
			return nil, fmt.Errorf("store: read raw responses: %w", err)
		}
		as, err := pgx.CollectRows(rs, scanAPIResponse)
		if err != nil {
			return nil, fmt.Errorf("store: read raw responses: %w", err)
		}
		for i := range as {
			byKey[as[i].Seq] = RawRow{Seq: as[i].Seq, Kind: RawAPIResponse, APIResponse: &as[i]}
		}
	}
	if len(ids[RawFetchComplete]) > 0 {
		rs, err := q.Query(ctx, `SELECT seq, fetch_id, completed_at, pages FROM raw.fetch_complete WHERE seq = ANY($1)`, ids[RawFetchComplete])
		if err != nil {
			return nil, fmt.Errorf("store: read raw fetch completions: %w", err)
		}
		cs, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (FetchComplete, error) {
			var c FetchComplete
			err := r.Scan(&c.Seq, &c.FetchID, &c.CompletedAt, &c.Pages)
			return c, err
		})
		if err != nil {
			return nil, fmt.Errorf("store: read raw fetch completions: %w", err)
		}
		for i := range cs {
			byKey[cs[i].Seq] = RawRow{Seq: cs[i].Seq, Kind: RawFetchComplete, FetchComplete: &cs[i]}
		}
	}
	if len(ids[RawImportFile]) > 0 {
		rs, err := q.Query(ctx, `SELECT seq, account_slug, format, file_name, sha256, size_bytes, imported_at, body
			FROM raw.import_file WHERE seq = ANY($1)`, ids[RawImportFile])
		if err != nil {
			return nil, fmt.Errorf("store: read raw import files: %w", err)
		}
		fs, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (ImportFile, error) {
			var f ImportFile
			err := r.Scan(&f.Seq, &f.AccountSlug, &f.Format, &f.FileName, &f.SHA256, &f.SizeBytes, &f.ImportedAt, &f.Body)
			return f, err
		})
		if err != nil {
			return nil, fmt.Errorf("store: read raw import files: %w", err)
		}
		for i := range fs {
			byKey[fs[i].Seq] = RawRow{Seq: fs[i].Seq, Kind: RawImportFile, ImportFile: &fs[i]}
		}
	}
	if len(ids[RawOperatorEntry]) > 0 {
		rs, err := q.Query(ctx, `SELECT seq, kind, payload, entered_at FROM raw.operator_entry WHERE seq = ANY($1)`, ids[RawOperatorEntry])
		if err != nil {
			return nil, fmt.Errorf("store: read raw operator entries: %w", err)
		}
		es, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (OperatorEntry, error) {
			var e OperatorEntry
			var payload []byte
			err := r.Scan(&e.Seq, &e.Kind, &payload, &e.EnteredAt)
			e.Payload = payload
			return e, err
		})
		if err != nil {
			return nil, fmt.Errorf("store: read raw operator entries: %w", err)
		}
		for i := range es {
			byKey[es[i].Seq] = RawRow{Seq: es[i].Seq, Kind: RawOperatorEntry, OperatorEntry: &es[i]}
		}
	}
	out := make([]RawRow, 0, len(keys))
	for _, k := range keys {
		r, ok := byKey[k.seq]
		if !ok {
			return nil, fmt.Errorf("store: raw row %d (%s) vanished while reading", k.seq, k.kind)
		}
		out = append(out, r)
	}
	return out, nil
}

const fetchColumns = `id, source, kind, account_key, period_start, period_end, run_id, started_at`

func scanFetch(r pgx.CollectableRow) (Fetch, error) {
	var f Fetch
	err := r.Scan(&f.ID, &f.Source, &f.Kind, &f.AccountKey, &f.PeriodStart, &f.PeriodEnd, &f.RunID, &f.StartedAt)
	return f, err
}

var apiResponseColumnList = []string{"seq", "fetch_id", "source", "endpoint", "params", "status",
	"content_type", "fetched_at", "body", "body_sha256"}

var apiResponseColumns = prefixed("", apiResponseColumnList)

func prefixed(p string, cols []string) string {
	s := ""
	for i, c := range cols {
		if i > 0 {
			s += ", "
		}
		s += p + c
	}
	return s
}

func scanAPIResponse(r pgx.CollectableRow) (APIResponse, error) {
	var a APIResponse
	var params []byte
	err := r.Scan(&a.Seq, &a.FetchID, &a.Source, &a.Endpoint, &params, &a.Status, &a.ContentType,
		&a.FetchedAt, &a.Body, &a.BodySHA256)
	a.Params = params
	return a, err
}
