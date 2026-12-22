package testpg

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/rknightion/finstore/internal/store"
)

const testRev = 1

func connect(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func count(t *testing.T, conn *pgx.Conn, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// Tests that run at once each get their own database: a row one writes is in no other. The
// databases are gone when the tests end, whatever sessions they left open.
func TestEachTestHasADatabaseOfItsOwn(t *testing.T) {
	const tests = 12
	names := make(chan string, tests)
	t.Run("at once", func(t *testing.T) {
		for i := range tests {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				url := Migrated(t, testRev)
				names <- DatabaseName(t, url)
				conn, err := pgx.Connect(context.Background(), UserURL(t, url, store.RoleApp))
				if err != nil {
					t.Fatal(err)
				}
				// Left open on purpose: the clean-up must drop the database all the same.
				if _, err := conn.Exec(context.Background(),
					"INSERT INTO raw.fetch (source, kind, run_id, started_at) VALUES ('test', 'sync', 1, now())"); err != nil {
					t.Fatal(err)
				}
				if n := count(t, conn, "SELECT count(*) FROM raw.fetch"); n != 1 {
					t.Errorf("%d rows, want only the one this test wrote", n)
				}
			})
		}
	})
	close(names)
	seen := make(map[string]bool)
	for name := range names {
		seen[name] = true
	}
	if len(seen) != tests {
		t.Fatalf("%d tests had %d databases: %v", tests, len(seen), seen)
	}
	server := connect(t, shared.srv.url("postgres"))
	if n := count(t, server, "SELECT count(*) FROM pg_database WHERE datname LIKE 'finstore_test_%'"); n != 0 {
		t.Errorf("%d databases outlived their tests", n)
	}
}

// Nothing can connect to a template, not even the superuser, so no test can be on one while it is
// being cloned.
func TestNothingConnectsToATemplate(t *testing.T) {
	url := Migrated(t, testRev)
	for _, role := range []string{Superuser, store.RoleOwner, store.RoleApp} {
		conn, err := pgx.Connect(context.Background(), UserURL(t, DatabaseURL(t, url, "finstore_template_1"), role))
		if err == nil {
			_ = conn.Close(context.Background())
			t.Errorf("%s connected to the template", role)
			continue
		}
		// 55000: the database exists and does not accept connections.
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55000" {
			t.Errorf("%s was refused for another reason: %v", role, err)
		}
	}
}

// What CREATE DATABASE does not copy from a template is on a clone all the same: the grants on the
// database and its settings. The roles are what a new server's would be, apart from the login.
func TestACloneMatchesADatabaseMigratedFromEmpty(t *testing.T) {
	ctx := context.Background()
	fresh := Start(t)
	if err := bootstrap(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if err := store.EnableMCPLogin(ctx, fresh, "mcp-secret"); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, UserURL(t, fresh, store.RoleOwner), testRev); err != nil {
		t.Fatal(err)
	}
	read := func(url string) map[string]string {
		conn := connect(t, url)
		got := make(map[string]string)
		for what, sql := range map[string]string{
			"grants on the database": "SELECT datacl::text FROM pg_database WHERE datname = current_database()",
			"database settings": `SELECT string_agg(setconfig::text, ' ') FROM pg_db_role_setting s
				JOIN pg_database d ON d.oid = s.setdatabase WHERE d.datname = current_database()`,
			"roles": `SELECT string_agg(concat_ws(' ', rolname, rolsuper, rolcanlogin, rolcreatedb, rolcreaterole,
				rolconnlimit, rolconfig), '; ' ORDER BY rolname) FROM pg_roles WHERE rolname LIKE 'finstore%'`,
			"relations": `SELECT string_agg(concat_ws(' ', c.oid::regclass, c.relkind, pg_get_userbyid(c.relowner), c.relacl), '; '
				ORDER BY c.oid::regclass::text) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname IN ('raw', 'core', 'sync', 'secret', 'agent')`,
		} {
			var v *string
			if err := conn.QueryRow(ctx, sql).Scan(&v); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if v == nil {
				t.Fatalf("%s: none, so the comparison would prove nothing", what)
			}
			got[what] = *v
		}
		return got
	}
	want, got := read(fresh), read(Migrated(t, testRev))
	if !strings.Contains(want["database settings"], "jit=off") {
		t.Fatalf("the settings read are not the database's: %q", want["database settings"])
	}
	for what := range want {
		if !reflect.DeepEqual(got[what], want[what]) {
			t.Errorf("%s:\nclone %s\nfresh %s", what, got[what], want[what])
		}
	}
}
