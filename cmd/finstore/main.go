// Command finstore is a self-hosted datastore for one person's bank data.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/rknightion/finstore/internal/app"
	"github.com/rknightion/finstore/internal/config"
	"github.com/rknightion/finstore/internal/ledger"
)

// Set at build time with -ldflags.
var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv)
	stop()
	os.Exit(code)
}

const usageText = `usage: finstore <command> [flags]

commands:
  serve                       run the HTTP and MCP server, the scheduler, and the Monzo and TrueLayer workers
  bootstrap                   create the database roles and schemas (superuser)
  migrate                     apply migrations and grants (owner)
  renormalise [--verify]      rebuild the normalised record from the stored source data (owner)
  account add                 create an account fed by statement or investment files
  account list                list accounts
  account accept-difference   record a known balance difference as accepted
  account accept-gap          record a gap between two statements as accepted
  account end                 end an account at a date, or clear its end
  account scope               set an account's scope, or clear it
  payee list|show             list payees, or show one payee with its keys, rules and series
  payee merge|separate|rename|class|category|recurring|clear
                              record an operator rule about a payee or a recurring series
  category name|clear         name a category, or clear its name
  txn class|clear             set the flow class of one transaction, or clear it
  import [--dry-run]          import one statement or investment file from standard input
  load-capture                load API responses captured before the service existed
  coverage [--json]           print what is held for each account, and the gaps
  healthcheck                 exit 0 when the local server is healthy
  version                     print the version
  help [command]              print usage for a command

Run "finstore <command> --help" for subcommands and flags.
Settings come from FINSTORE_ environment variables; see docs/configuration.md.
`

const accountUsageText = `usage: finstore account <subcommand> [flags]

subcommands:
  add                 create an account fed by statement or investment files
  list                list accounts
  accept-difference   record a known balance difference as accepted
  accept-gap          record a gap between two statements as accepted
  end                 end an account at a date, or clear its end
  scope               set an account's scope, or clear it

Run "finstore account <subcommand> --help" for flags.
`

const payeeUsageText = `usage: finstore payee <subcommand> [flags]

subcommands:
  list        list payees
  show        show one payee with its keys, rules and series
  merge       merge a payee key into another
  separate    prevent a payee key from merging into another
  rename      set a display name for a payee
  class       set a flow class for a payee
  category    set a category for a payee
  recurring   record a decision about a recurring series
  clear       remove an operator rule on a payee or series

Run "finstore payee <subcommand> --help" for flags.
`

const categoryUsageText = `usage: finstore category <subcommand> [flags]

subcommands:
  name    set a display name for a category
  clear   remove the display name of a category

Run "finstore category <subcommand> --help" for flags.
`

const txnUsageText = `usage: finstore txn <subcommand> [flags]

subcommands:
  class   set the flow class of one transaction
  clear   remove the flow class override of one transaction

Run "finstore txn <subcommand> --help" for flags.
`

// exitUsage is returned for a command line that cannot be understood.
const exitUsage = 64

type cli struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
}

func (c cli) newFlags(name string) *flag.FlagSet {
	return flag.NewFlagSet("finstore "+name, flag.ContinueOnError)
}

// parseFlags parses fs against args. On -h/--help it writes usage to stdout and returns
// (app.ExitOK, false). On invalid flags or stray positional arguments it writes to stderr and
// returns (exitUsage, false).
func (c cli) parseFlags(fs *flag.FlagSet, args []string) (int, bool) {
	var buf bytes.Buffer
	fs.SetOutput(&buf)
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(c.stdout)
		fs.Usage()
		return app.ExitOK, false
	}
	if err != nil {
		_, _ = c.stderr.Write(buf.Bytes())
		return exitUsage, false
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "%s: unexpected argument %q\n", fs.Name(), fs.Arg(0))
		return exitUsage, false
	}
	return 0, true
}

func (c cli) loadEnv() (app.Env, bool) {
	cfg, err := config.Load(c.getenv)
	if err != nil {
		_, _ = fmt.Fprintln(c.stderr, "finstore:", err)
		return app.Env{}, false
	}
	return app.Env{Cfg: cfg, Stdin: c.stdin, Stdout: c.stdout, Stderr: c.stderr, Version: version}, true
}

// requireFlags reports whether every named string flag has a value; it prints what is missing
// otherwise.
func (c cli) requireFlags(command string, required map[string]string) bool {
	var missing []string
	for name, value := range required {
		if value == "" {
			missing = append(missing, "--"+name)
		}
	}
	if len(missing) == 0 {
		return true
	}
	slices.Sort(missing)
	_, _ = fmt.Fprintf(c.stderr, "finstore %s: %s required\n", command, strings.Join(missing, ", "))
	return false
}

func (c cli) handleGroupArgs(ctx context.Context, group, expected, usage string, args []string, self func(context.Context, []string) int) (int, bool) {
	if len(args) == 0 {
		_, _ = fmt.Fprintf(c.stderr, "finstore %s: expected %s\n\n%s", group, expected, usage)
		return exitUsage, true
	}
	switch args[0] {
	case "-h", "--help":
		_, _ = fmt.Fprint(c.stdout, usage)
		return app.ExitOK, true
	case "help":
		if len(args) == 1 || args[1] == "help" || args[1] == "-h" || args[1] == "--help" {
			_, _ = fmt.Fprint(c.stdout, usage)
			return app.ExitOK, true
		}
		return self(ctx, append(slices.Clone(args[1:]), "--help")), true
	}
	return 0, false
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usageText)
		return exitUsage
	}
	command, rest := args[0], args[1:]
	switch command {
	case "-h", "--help":
		_, _ = fmt.Fprint(stdout, usageText)
		return app.ExitOK
	case "help":
		if len(rest) == 0 || rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help" {
			_, _ = fmt.Fprint(stdout, usageText)
			return app.ExitOK
		}
		return run(ctx, append(slices.Clone(rest), "--help"), stdin, stdout, stderr, getenv)
	}

	c := cli{stdin: stdin, stdout: stdout, stderr: stderr, getenv: getenv}

	switch command {
	case "version":
		if code, ok := c.parseFlags(c.newFlags(command), rest); !ok {
			return code
		}
		_, _ = fmt.Fprintf(stdout, "finstore %s (commit %s, built %s)\n", version, commit, buildDate)
		return app.ExitOK
	case "serve":
		if code, ok := c.parseFlags(c.newFlags(command), rest); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.Serve(ctx, env, nil)
	case "bootstrap":
		if code, ok := c.parseFlags(c.newFlags(command), rest); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.Bootstrap(ctx, env)
	case "migrate":
		if code, ok := c.parseFlags(c.newFlags(command), rest); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.Migrate(ctx, env)
	case "renormalise":
		fs := c.newFlags(command)
		verify := fs.Bool("verify", false, "rebuild a copy, compare it with the live record, and change nothing")
		if code, ok := c.parseFlags(fs, rest); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.Renormalise(ctx, env, *verify)
	case "account":
		return c.runAccount(ctx, rest)
	case "payee":
		return c.runPayee(ctx, rest)
	case "category":
		return c.runCategory(ctx, rest)
	case "txn":
		return c.runTxn(ctx, rest)
	case "import":
		fs := c.newFlags(command)
		account := fs.String("account", "", "slug of the account the statement belongs to, or of the platform for an investment file")
		format := fs.String("format", "", "the file's format: "+strings.Join(app.ImportFormats(), ", "))
		name := fs.String("name", "", "the file's name, kept for reference")
		dryRun := fs.Bool("dry-run", false, "check and preview the import without storing anything")
		if code, ok := c.parseFlags(fs, rest); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"account": *account, "format": *format}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		if *dryRun {
			return app.ImportDryRun(ctx, env, *account, *format, *name)
		}
		return app.Import(ctx, env, *account, *format, *name)
	case "load-capture":
		fs := c.newFlags(command)
		var dirs stringList
		fs.Var(&dirs, "dir", "a capture directory; repeat the flag to load several together")
		if code, ok := c.parseFlags(fs, rest); !ok {
			return code
		}
		if len(dirs) == 0 || slices.Contains(dirs, "") {
			_, _ = fmt.Fprintln(c.stderr, "finstore load-capture: --dir is required")
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.LoadCapture(ctx, env, dirs)
	case "coverage":
		fs := c.newFlags(command)
		asJSON := fs.Bool("json", false, "print JSON")
		if code, ok := c.parseFlags(fs, rest); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.Coverage(ctx, env, *asJSON)
	case "healthcheck":
		if code, ok := c.parseFlags(c.newFlags(command), rest); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.Healthcheck(ctx, env)
	default:
		_, _ = fmt.Fprintf(stderr, "finstore: unknown command %q\n\n%s", command, usageText)
		return exitUsage
	}
}

func (c cli) runAccount(ctx context.Context, args []string) int {
	if code, handled := c.handleGroupArgs(ctx, "account", "add, list, accept-difference, accept-gap, end or scope", accountUsageText, args, c.runAccount); handled {
		return code
	}
	switch args[0] {
	case "add":
		fs := c.newFlags("account add")
		var spec app.AccountSpec
		fs.StringVar(&spec.Slug, "slug", "", "short name used in commands and views, such as bank-joint")
		fs.StringVar(&spec.Type, "type", "", "current, joint, savings, mortgage or platform")
		fs.StringVar(&spec.Provider, "provider", "", "for --type platform only: fidelity, aviva or freetrade")
		fs.StringVar(&spec.Currency, "currency", "GBP", "three-letter currency code")
		fs.StringVar(&spec.Name, "name", "", "display name")
		fs.BoolVar(&spec.ExpectsImports, "expects-imports", false, "report an import as due when the newest statement is over 35 days old (70 days for an investment account's newest valuation)")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags("account add", map[string]string{"slug": spec.Slug, "type": spec.Type, "name": spec.Name}) {
			return exitUsage
		}
		if spec.Type == "platform" && spec.Provider == "" {
			_, _ = fmt.Fprintln(c.stderr, "finstore account add: --provider is required for --type platform")
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.AccountAdd(ctx, env, spec)
	case "list":
		if code, ok := c.parseFlags(c.newFlags("account list"), args[1:]); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.AccountList(ctx, env)
	case "accept-difference":
		fs := c.newFlags("account accept-difference")
		slug := fs.String("slug", "", "slug of the account")
		reason := fs.String("reason", "", "why the difference is accepted")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags("account accept-difference", map[string]string{"slug": *slug, "reason": *reason}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.AcceptDifference(ctx, env, *slug, *reason)
	case "accept-gap":
		fs := c.newFlags("account accept-gap")
		slug := fs.String("slug", "", "slug of the account")
		from := fs.String("from", "", "the last date of the statement before the gap, YYYY-MM-DD, as coverage shows it")
		to := fs.String("to", "", "the first date of the statement after the gap, YYYY-MM-DD, as coverage shows it")
		reason := fs.String("reason", "", "why the gap is accepted")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags("account accept-gap", map[string]string{"slug": *slug, "from": *from, "to": *to, "reason": *reason}) {
			return exitUsage
		}
		after, err1 := time.Parse(time.DateOnly, *from)
		before, err2 := time.Parse(time.DateOnly, *to)
		if err1 != nil || err2 != nil {
			_, _ = fmt.Fprintln(c.stderr, "finstore account accept-gap: --from and --to must be YYYY-MM-DD")
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.AcceptGap(ctx, env, *slug, after, before, *reason)
	case "end":
		fs := c.newFlags("account end")
		slug := fs.String("slug", "", "slug of the account")
		lastDate := fs.String("last-date", "", "the last day the account has transactions on, YYYY-MM-DD")
		clear := fs.Bool("clear", false, "remove the account's end instead")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if *slug == "" || (*lastDate == "") == !*clear {
			_, _ = fmt.Fprintln(c.stderr, "finstore account end: --slug and exactly one of --last-date and --clear are required")
			return exitUsage
		}
		var endDate *time.Time
		if !*clear {
			d, err := time.Parse(time.DateOnly, *lastDate)
			if err != nil {
				_, _ = fmt.Fprintln(c.stderr, "finstore account end: --last-date must be YYYY-MM-DD")
				return exitUsage
			}
			endDate = &d
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.AccountEnd(ctx, env, *slug, endDate)
	case "scope":
		fs := c.newFlags("account scope")
		slug := fs.String("slug", "", "slug of the account")
		scope := fs.String("scope", "", "personal, joint or business")
		clear := fs.Bool("clear", false, "remove the account's scope setting instead")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if *slug == "" || (*scope == "") == !*clear {
			_, _ = fmt.Fprintln(c.stderr, "finstore account scope: --slug and exactly one of --scope and --clear are required")
			return exitUsage
		}
		var scopePtr *string
		if !*clear {
			scopePtr = scope
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.AccountScope(ctx, env, *slug, scopePtr)
	default:
		_, _ = fmt.Fprintf(c.stderr, "finstore account: unknown subcommand %q\n", args[0])
		return exitUsage
	}
}

func (c cli) runPayee(ctx context.Context, args []string) int {
	if code, handled := c.handleGroupArgs(ctx, "payee", "list, show, merge, separate, rename, class, category, recurring or clear", payeeUsageText, args, c.runPayee); handled {
		return code
	}
	command := "payee " + args[0]
	fs := c.newFlags(command)
	keyFlag := func() *string {
		return fs.String("key", "", "the payee key, such as mg:<group id> or n:<name>")
	}
	switch args[0] {
	case "list":
		query := fs.String("query", "", "only payees whose name contains this text (case-insensitive)")
		limit := fs.Int("limit", app.DefaultPayeeListLimit, "the most payees to print")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeList(ctx, env, *query, *limit)
	case "show":
		key := keyFlag()
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"key": *key}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeShow(ctx, env, *key)
	case "merge":
		key := keyFlag()
		into := fs.String("into", "", "the payee key to merge into")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"key": *key, "into": *into}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeMerge(ctx, env, *key, *into)
	case "separate":
		key := keyFlag()
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"key": *key}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeSeparate(ctx, env, *key)
	case "rename":
		key := keyFlag()
		name := fs.String("name", "", "the display name")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"key": *key, "name": *name}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeRename(ctx, env, *key, *name)
	case "class":
		key := keyFlag()
		class := fs.String("class", "", "the flow class: "+strings.Join(ledger.FlowClasses, ", "))
		employer := fs.Bool("employer", false, "the payee is an employer (only with --class income)")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"key": *key, "class": *class}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeClass(ctx, env, *key, *class, *employer)
	case "category":
		key := keyFlag()
		category := fs.String("category", "", "the category")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"key": *key, "category": *category}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeCategory(ctx, env, *key, *category)
	case "recurring":
		series := fs.String("series", "", "the series key, such as sub:<payee key>")
		decision := fs.String("decision", "", "confirm, ignore or not-recurring")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"series": *series, "decision": *decision}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeRecurring(ctx, env, *series, *decision)
	case "clear":
		key := keyFlag()
		series := fs.String("series", "", "the series key whose decision to remove")
		what := fs.String("what", "", "what to remove from --key: merge, separate, name, class or category")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if (*series == "") == (*key == "") || (*series != "" && *what != "") || (*key != "" && *what == "") {
			_, _ = fmt.Fprintln(c.stderr, "finstore payee clear: either --key with --what, or --series alone, is required")
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.PayeeClear(ctx, env, *key, *what, *series)
	default:
		_, _ = fmt.Fprintf(c.stderr, "finstore payee: unknown subcommand %q\n", args[0])
		return exitUsage
	}
}

func (c cli) runTxn(ctx context.Context, args []string) int {
	if code, handled := c.handleGroupArgs(ctx, "txn", "class or clear", txnUsageText, args, c.runTxn); handled {
		return code
	}
	command := "txn " + args[0]
	fs := c.newFlags(command)
	id := fs.String("id", "", "the transaction id, as agent.transactions shows it")
	switch args[0] {
	case "class":
		class := fs.String("class", "", "the flow class: "+strings.Join(ledger.FlowClasses, ", "))
		employer := fs.Bool("employer", false, "the transaction is pay from an employer (only with --class income)")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"id": *id, "class": *class}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.TxnClass(ctx, env, *id, *class, *employer)
	case "clear":
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"id": *id}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.TxnClear(ctx, env, *id)
	default:
		_, _ = fmt.Fprintf(c.stderr, "finstore txn: unknown subcommand %q\n", args[0])
		return exitUsage
	}
}

func (c cli) runCategory(ctx context.Context, args []string) int {
	if code, handled := c.handleGroupArgs(ctx, "category", "name or clear", categoryUsageText, args, c.runCategory); handled {
		return code
	}
	command := "category " + args[0]
	fs := c.newFlags(command)
	category := fs.String("category", "", "the category, as agent.transactions shows it")
	switch args[0] {
	case "name":
		name := fs.String("name", "", "the display name")
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"category": *category, "name": *name}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.CategoryName(ctx, env, *category, *name)
	case "clear":
		if code, ok := c.parseFlags(fs, args[1:]); !ok {
			return code
		}
		if !c.requireFlags(command, map[string]string{"category": *category}) {
			return exitUsage
		}
		env, ok := c.loadEnv()
		if !ok {
			return app.ExitError
		}
		return app.CategoryClear(ctx, env, *category)
	default:
		_, _ = fmt.Fprintf(c.stderr, "finstore category: unknown subcommand %q\n", args[0])
		return exitUsage
	}
}

// stringList collects a repeated string flag.
type stringList []string

func (l *stringList) String() string { return fmt.Sprint([]string(*l)) }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}
