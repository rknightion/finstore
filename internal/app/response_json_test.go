package app_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rknightion/finstore/internal/app"
	"github.com/rknightion/finstore/internal/config"
	"github.com/rknightion/finstore/internal/ledger"
	"github.com/rknightion/finstore/internal/monzo"
	"github.com/rknightion/finstore/internal/store"
	"github.com/rknightion/finstore/internal/testpg"
	"github.com/rknightion/finstore/internal/truelayer"
)

func TestResponseSingleJSONValue(t *testing.T) {
	for _, tc := range []struct {
		n                  ledger.SourceNormaliser
		endpoint, document string
	}{
		{monzo.Normaliser{}, "/transactions", `{"transactions":[]}`},
		{truelayer.Normaliser{Connection: truelayer.ConnLloyds}, "/data/v1/accounts", `{"results":[]}`},
	} {
		check := func(body string) error {
			_, err := tc.n.NormaliseResponse(ledger.Response{Endpoint: tc.endpoint, Status: 200, Body: []byte(body)}, time.UTC)
			return err
		}
		for _, body := range []string{tc.document, " \t" + tc.document + "\r\n"} {
			if err := check(body); err != nil {
				t.Errorf("%s rejected a single document: %v", tc.endpoint, err)
			}
		}
		for _, suffix := range []string{"}", " ]", " junk", " {}"} {
			if check(tc.document+suffix) == nil {
				t.Errorf("%s accepted suffix %q", tc.endpoint, suffix)
			}
		}
	}
}

func TestRenormaliseSingleJSONValue(t *testing.T) {
	ctx := context.Background()
	super := testpg.Migrated(t, 10)
	cfg := config.Config{OwnerDatabaseURL: testpg.UserURL(t, super, store.RoleOwner), Timezone: time.UTC}
	st, err := store.Open(ctx, testpg.UserURL(t, super, store.RoleApp))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	var bodies []string
	for _, r := range []struct{ source, endpoint, body string }{
		{"monzo", "/accounts", `{"accounts":[{"id":"discard-canary","type":"uk_retail"}]}}`},
		{"monzo", "/accounts", ` {"accounts":[{"id":"keep","type":"uk_retail"}]} `},
		{ledger.SourceTrueLayerLloyds, "/data/v1/accounts", `{"results":[{"display_name":"discard-canary","account_number":{"sort_code":"11","number":"22"}}]}]`},
		{ledger.SourceTrueLayerLloyds, "/data/v1/accounts", `{"results":[{"account_number":{"sort_code":"33","number":"44"}}]}`},
	} {
		fid, err := store.InsertFetch(ctx, st.DB(), store.Fetch{Source: r.source, Kind: "sync", RunID: 1, StartedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.InsertAPIResponse(ctx, st.DB(), store.APIResponse{FetchID: fid, Source: r.source, Endpoint: r.endpoint,
			Status: 200, ContentType: "application/json", FetchedAt: at, Body: []byte(r.body)})
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, r.body)
	}
	for _, verify := range []bool{false, true} {
		code, logs := runCLI(cfg, nil, func(ctx context.Context, e app.Env) int { return app.Renormalise(ctx, e, verify) })
		if strings.Contains(logs, "discard-canary") {
			t.Error("renormalise logged a response value")
		}
		if code != app.ExitOK {
			t.Fatalf("renormalise verify=%t exited %d", verify, code)
		}
	}
	var rev int
	if err := st.DB().QueryRow(ctx, `SELECT normaliser_rev FROM core.projection_state`).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	if rev <= 10 {
		t.Error("rebuild did not advance past the revision that accepted trailing delimiters")
	}
	var raw, keys []string
	if err := st.DB().QueryRow(ctx, `SELECT array_agg(convert_from(body,'UTF8') ORDER BY seq) FROM raw.api_response`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(raw, bodies) {
		t.Error("rebuild changed stored response bytes")
	}
	if err := st.DB().QueryRow(ctx, `SELECT array_agg(source_key ORDER BY source) FROM core.account`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"keep", "33 44"}) {
		t.Errorf("expected only the two valid accounts, got %d accounts", len(keys))
	}
}
