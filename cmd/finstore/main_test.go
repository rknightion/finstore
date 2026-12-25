package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/rknightion/finstore/internal/app"
	"github.com/rknightion/finstore/internal/telemetry/telemetrytest"
)

// withVersion sets the build version for one test.
func withVersion(t *testing.T, v string) {
	t.Helper()
	old := version
	version = v
	t.Cleanup(func() { version = old })
}

// The binary passes its build version to telemetry. A command that fails for want of its
// database settings still exports its root span, so it is the cheapest command to observe.
func TestTheBuildVersionReachesTelemetry(t *testing.T) {
	withVersion(t, "main-1234567")
	sink := telemetrytest.New(t)
	code, _, errOut := runWith(t, map[string]string{"FINSTORE_OTLP_ENDPOINT": sink.URL(), "FINSTORE_ENVIRONMENT": "test"}, "coverage")
	if code != 1 || !strings.Contains(errOut, "FINSTORE_DATABASE_URL") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
	spans := sink.Spans()
	if len(spans) != 1 || spans[0].Name != "finstore coverage" {
		t.Fatalf("spans = %+v, want the coverage command's root span", spans)
	}
	if got := spans[0].Resource["service.version"]; got != "main-1234567" {
		t.Errorf("service.version = %q, want the build version", got)
	}
}

// Leak test 6 at the binary: bootstrap, the health check, version and help set no telemetry up,
// so nothing reaches the collector even with every setting present.
func TestBootstrapHealthcheckVersionAndHelpExportNothing(t *testing.T) {
	sink := telemetrytest.New(t)
	env := map[string]string{
		"FINSTORE_OTLP_ENDPOINT":          sink.URL(),
		"FINSTORE_LISTEN_ADDR":            "127.0.0.1:1",
		"FINSTORE_LOG_LEVEL":              "debug",
		"FINSTORE_SUPERUSER_DATABASE_URL": "host=127.0.0.1 port=1 user=superuser password=CANARY-PASSWORD dbname=finstore",
		"FINSTORE_APP_PASSWORD":           "CANARY-APP",
		"FINSTORE_OWNER_PASSWORD":         "CANARY-OWNER",
	}
	for _, args := range [][]string{{"bootstrap"}, {"healthcheck"}, {"version"}, {"help"}, {"--help"}, {"-h"}} {
		runWith(t, env, args...)
	}
	if reqs := sink.Requests(); len(reqs) != 0 {
		t.Fatalf("%d requests reached the collector: %v", len(reqs), sink.Paths())
	}
}

func runWith(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, strings.NewReader(""), &out, &errOut, func(k string) string { return env[k] })
	return code, out.String(), errOut.String()
}

func TestVersionPrintsBuildFacts(t *testing.T) {
	code, out, _ := runWith(t, nil, "version")
	if code != 0 || !strings.HasPrefix(out, "finstore ") {
		t.Fatalf("code %d, output %q", code, out)
	}
}

func TestUnknownCommandAndNoCommandPrintUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"nope"}} {
		code, _, errOut := runWith(t, nil, args...)
		if code != exitUsage || !strings.Contains(errOut, "usage:") {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
}

// A command run without its settings must name every missing variable without values and never start work.
func TestCommandsNameTheMissingVariable(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{
			args: []string{"bootstrap"},
			want: []string{"FINSTORE_SUPERUSER_DATABASE_URL", "FINSTORE_APP_PASSWORD", "FINSTORE_OWNER_PASSWORD"},
		},
		{
			args: []string{"migrate"},
			want: []string{"FINSTORE_OWNER_DATABASE_URL"},
		},
		{
			args: []string{"coverage"},
			want: []string{"FINSTORE_DATABASE_URL"},
		},
	}
	for _, tc := range cases {
		code, _, errOut := runWith(t, nil, tc.args...)
		if code != 1 {
			t.Errorf("%v: code %d, stderr %q, want 1", tc.args, code, errOut)
		}
		for _, variable := range tc.want {
			if !strings.Contains(errOut, variable) {
				t.Errorf("%v: stderr %q, want %s", tc.args, errOut, variable)
			}
		}
	}

	const canary = "SECRET-BOOTSTRAP-CANARY"
	code, _, errOut := runWith(t, map[string]string{"FINSTORE_APP_PASSWORD": canary}, "bootstrap")
	if code != 1 || !strings.Contains(errOut, "FINSTORE_SUPERUSER_DATABASE_URL") || !strings.Contains(errOut, "FINSTORE_OWNER_PASSWORD") {
		t.Fatalf("partial bootstrap: code %d, stderr %q", code, errOut)
	}
	if strings.Contains(errOut, "FINSTORE_APP_PASSWORD") || strings.Contains(errOut, canary) {
		t.Fatalf("partial bootstrap leaked set variable or value: %q", errOut)
	}
}

func TestAStrayArgumentIsRefused(t *testing.T) {
	code, _, errOut := runWith(t, nil, "migrate", "extra")
	if code != exitUsage || !strings.Contains(errOut, "unexpected argument") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
}

func TestAccountEndNeedsASlugAndExactlyOneOfLastDateAndClear(t *testing.T) {
	for _, args := range [][]string{
		{"account", "end", "--last-date", "2024-08-21"},
		{"account", "end", "--slug", "bank-joint"},
		{"account", "end", "--slug", "bank-joint", "--last-date", "2024-08-21", "--clear"},
		{"account", "end", "--slug", "bank-joint", "--last-date", "21/08/2024"},
	} {
		code, _, errOut := runWith(t, nil, args...)
		if code != exitUsage || !strings.Contains(errOut, "finstore account end") {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
	// A well-formed command goes on to need the database.
	code, _, errOut := runWith(t, nil, "account", "end", "--slug", "bank-joint", "--clear")
	if code != 1 || !strings.Contains(errOut, "FINSTORE_DATABASE_URL") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
}

func TestAccountAcceptGapNeedsASlugAndBothDates(t *testing.T) {
	for _, args := range [][]string{
		{"account", "accept-gap", "--from", "2030-01-31", "--to", "2030-03-01"},
		{"account", "accept-gap", "--slug", "bank-joint", "--to", "2030-03-01"},
		{"account", "accept-gap", "--slug", "bank-joint", "--from", "2030-01-31"},
		{"account", "accept-gap", "--slug", "bank-joint", "--from", "31/01/2030", "--to", "2030-03-01"},
	} {
		code, _, errOut := runWith(t, nil, args...)
		if code != exitUsage || !strings.Contains(errOut, "finstore account accept-gap") {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
	// A well-formed command goes on to need the database.
	code, _, errOut := runWith(t, nil, "account", "accept-gap", "--slug", "bank-joint", "--from", "2030-01-31",
		"--to", "2030-03-01", "--reason", "made-up")
	if code != 1 || !strings.Contains(errOut, "FINSTORE_DATABASE_URL") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
}

func TestImportNeedsAccountAndFormat(t *testing.T) {
	code, _, errOut := runWith(t, nil, "import", "--account", "a")
	if code != exitUsage || !strings.Contains(errOut, "--format") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
	// --dry-run is listed in help, accepted by flag parsing, and reaches the database check.
	code, out, errOut := runWith(t, nil, "import", "--help")
	if code != 0 || errOut != "" || !strings.Contains(out, "-dry-run") {
		t.Fatalf("import --help: code %d, stdout %q, stderr %q", code, out, errOut)
	}
	var outBuf, errBuf bytes.Buffer
	code = run(context.Background(), []string{"import", "--account", "a", "--format", "manual-csv", "--dry-run"},
		strings.NewReader("date,type,amount,balance_after,description\n"), &outBuf, &errBuf, func(string) string { return "" })
	if code != 1 || !strings.Contains(errBuf.String(), "FINSTORE_DATABASE_URL") {
		t.Fatalf("import --dry-run without database: code %d, stderr %q", code, errBuf.String())
	}
}

// A setting that does not parse stops every command, with the variable's name and not its value.
func TestABadSettingStopsTheCommandWithoutEchoingIt(t *testing.T) {
	code, _, errOut := runWith(t, map[string]string{"FINSTORE_MONZO_WINDOW": "VALUE-MARKER"}, "coverage")
	if code != 1 || !strings.Contains(errOut, "FINSTORE_MONZO_WINDOW") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
	if strings.Contains(errOut, "VALUE-MARKER") {
		t.Fatalf("stderr echoes the value: %q", errOut)
	}
}

func TestPayeeCategoryAndScopeCommandsTakeFlagsOnly(t *testing.T) {
	for _, args := range [][]string{
		{"payee"},
		{"payee", "nonsense"},
		{"payee", "show"},
		{"payee", "show", "--key", "n:a", "stray"},
		{"payee", "list", "stray"},
		{"payee", "merge", "--key", "n:made-up"},
		{"payee", "merge", "--into", "n:made-up"},
		{"payee", "merge", "--key", "n:a", "--into", "n:b", "stray"},
		{"payee", "separate"},
		{"payee", "rename", "--key", "n:a"},
		{"payee", "class", "--key", "n:a"},
		{"payee", "category", "--key", "n:a"},
		{"payee", "recurring", "--series", "sub:n:a"},
		{"payee", "clear", "--key", "n:a"},
		{"payee", "clear", "--series", "sub:n:a", "--what", "name"},
		{"payee", "clear"},
		{"category"},
		{"txn"},
		{"txn", "nonsense"},
		{"txn", "class", "--id", "made-up"},
		{"txn", "class", "--class", "income"},
		{"txn", "clear"},
		{"category", "name", "--category", "made-up"},
		{"category", "clear"},
		{"account", "scope", "--slug", "bank-joint"},
		{"account", "scope", "--scope", "joint"},
		{"account", "scope", "--slug", "bank-joint", "--scope", "joint", "--clear"},
	} {
		code, _, errOut := runWith(t, nil, args...)
		if code != exitUsage || errOut == "" {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
	// Well-formed commands go on to need the database.
	for _, args := range [][]string{
		{"payee", "merge", "--key", "n:a", "--into", "mg:b"},
		{"payee", "list"},
		{"payee", "list", "--query", "made-up", "--limit", "5"},
		{"payee", "show", "--key", "n:a"},
		{"payee", "recurring", "--series", "sub:n:a", "--decision", "not-recurring"},
		{"payee", "clear", "--key", "n:a", "--what", "class"},
		{"payee", "clear", "--series", "sub:n:a"},
		{"category", "name", "--category", "made-up", "--name", "Made up"},
		{"txn", "class", "--id", "11111111-1111-4111-8111-111111111111", "--class", "income", "--employer"},
		{"txn", "clear", "--id", "11111111-1111-4111-8111-111111111111"},
		{"account", "scope", "--slug", "bank-joint", "--clear"},
	} {
		code, _, errOut := runWith(t, nil, args...)
		if code != 1 || !strings.Contains(errOut, "FINSTORE_DATABASE_URL") {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
	// A refused entry stops before the database is needed, and says why.
	code, _, errOut := runWith(t, nil, "payee", "class", "--key", "n:a", "--class", "spending", "--employer")
	if code != 1 || !strings.Contains(errOut, "employer") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
}

func TestHelpWorksWithoutValidConfigOnEveryCommandGroupAndLeaf(t *testing.T) {
	badEnv := map[string]string{"FINSTORE_MONZO_WINDOW": "not-a-duration"}
	targets := [][]string{
		{},
		{"serve"},
		{"bootstrap"},
		{"migrate"},
		{"renormalise"},
		{"account"},
		{"account", "add"},
		{"account", "list"},
		{"account", "accept-difference"},
		{"account", "accept-gap"},
		{"account", "end"},
		{"account", "scope"},
		{"payee"},
		{"payee", "list"},
		{"payee", "show"},
		{"payee", "merge"},
		{"payee", "separate"},
		{"payee", "rename"},
		{"payee", "class"},
		{"payee", "category"},
		{"payee", "recurring"},
		{"payee", "clear"},
		{"category"},
		{"category", "name"},
		{"category", "clear"},
		{"txn"},
		{"txn", "class"},
		{"txn", "clear"},
		{"import"},
		{"load-capture"},
		{"coverage"},
		{"healthcheck"},
		{"version"},
	}
	for _, base := range targets {
		for _, suffix := range []string{"--help", "-h"} {
			args := append(append([]string(nil), base...), suffix)
			code, out, errOut := runWith(t, badEnv, args...)
			if code != 0 || out == "" || errOut != "" {
				t.Errorf("%v: code=%d stdout=%q stderr=%q, want code 0 with stdout only", args, code, out, errOut)
			}
		}
		helpArgs := append([]string{"help"}, base...)
		code, out, errOut := runWith(t, badEnv, helpArgs...)
		if code != 0 || out == "" || errOut != "" {
			t.Errorf("%v: code=%d stdout=%q stderr=%q, want code 0 with stdout only", helpArgs, code, out, errOut)
		}
	}
	for _, group := range []string{"account", "payee", "category", "txn"} {
		code, out, errOut := runWith(t, badEnv, group, "help")
		if code != 0 || out == "" || errOut != "" {
			t.Errorf("%s help: code=%d stdout=%q stderr=%q, want code 0 with stdout only", group, code, out, errOut)
		}
	}
}

func TestTopLevelHelpMentionsTrueLayerMCPAndInvestmentFiles(t *testing.T) {
	code, out, errOut := runWith(t, nil, "help")
	if code != 0 || errOut != "" {
		t.Fatalf("code=%d stderr=%q", code, errOut)
	}
	for _, want := range []string{"TrueLayer", "MCP", "investment file"} {
		if !strings.Contains(out, want) {
			t.Errorf("finstore help omits %q:\n%s", want, out)
		}
	}
}

func TestPayeeListAndRecurringRejectKeyFlagAndOmitItFromHelp(t *testing.T) {
	for _, sub := range []string{"list", "recurring"} {
		code, out, errOut := runWith(t, nil, "payee", sub, "--key", "x")
		if code != exitUsage || out != "" || errOut == "" {
			t.Errorf("payee %s --key x: code=%d stdout=%q stderr=%q, want exit %d on stderr", sub, code, out, errOut, exitUsage)
		}
		code, out, errOut = runWith(t, nil, "payee", sub, "--help")
		if code != 0 || errOut != "" {
			t.Fatalf("payee %s --help: code=%d stderr=%q", sub, code, errOut)
		}
		if strings.Contains(out, "-key") {
			t.Errorf("payee %s --help mentions -key:\n%s", sub, out)
		}
	}
}

func TestImportHelpListsEveryRegisteredFormat(t *testing.T) {
	formats := app.ImportFormats()
	if len(formats) == 0 {
		t.Fatal("app.ImportFormats() returned no formats")
	}
	code, out, errOut := runWith(t, map[string]string{"FINSTORE_MONZO_WINDOW": "not-a-duration"}, "import", "--help")
	if code != 0 || errOut != "" {
		t.Fatalf("import --help: code=%d stderr=%q", code, errOut)
	}
	for _, format := range formats {
		if !strings.Contains(out, format) {
			t.Errorf("import --help omits registered format %q:\n%s", format, out)
		}
	}
}

func TestMissingRequiredFlagsExit64WithoutDatabase(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"account", "accept-difference", "--slug", "bank-joint"}, "--reason"},
		{[]string{"account", "accept-gap", "--slug", "bank-joint", "--from", "2030-01-31", "--to", "2030-03-01"}, "--reason"},
		{[]string{"account", "add", "--type", "joint", "--name", "Joint"}, "--slug"},
		{[]string{"account", "add", "--slug", "bank-joint", "--name", "Joint"}, "--type"},
		{[]string{"account", "add", "--slug", "bank-joint", "--type", "joint"}, "--name"},
		{[]string{"account", "add", "--slug", "pf", "--type", "platform", "--name", "Platform"}, "--provider"},
		{[]string{"load-capture"}, "--dir"},
		{[]string{"load-capture", "--dir", ""}, "--dir"},
	}
	for _, tc := range cases {
		code, out, errOut := runWith(t, nil, tc.args...)
		if code != exitUsage || out != "" || !strings.Contains(errOut, tc.want) {
			t.Errorf("%v: code=%d stdout=%q stderr=%q, want exit %d naming %s", tc.args, code, out, errOut, exitUsage, tc.want)
		}
	}
	for _, args := range [][]string{
		{"account", "accept-difference", "--slug", "bank-joint", "--reason", "made-up"},
		{"account", "add", "--slug", "bank-joint", "--type", "joint", "--name", "Joint"},
		{"load-capture", "--dir", "/tmp/made-up"},
	} {
		code, _, errOut := runWith(t, nil, args...)
		if code != 1 || !strings.Contains(errOut, "FINSTORE_DATABASE_URL") {
			t.Errorf("%v: code=%d stderr=%q, want exit 1 naming FINSTORE_DATABASE_URL", args, code, errOut)
		}
	}
}
