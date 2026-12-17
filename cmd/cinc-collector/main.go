// Command cinc-collector is the Cinc Collector binary: a Chef
// Automate-compatible data-collector backend, query API for Cinc Console,
// and InSpec profile store, backed by SereneDB.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/retention"
	"github.com/cinc-project/cinc-collector/internal/store"
	"github.com/cinc-project/cinc-collector/server"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out *os.File) error {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-version":
			_, _ = fmt.Fprintf(out, "cinc-collector %s (commit %s, built %s)\n", version, commit, buildDate)
			return nil
		case "healthcheck":
			return runHealthcheck(args[1:])
		case "migrate":
			return runMigrate(args[1:])
		case "token":
			return runToken(args[1:])
		case "namespace":
			return runNamespace(args[1:])
		case "retention":
			return runRetention(args[1:], out)
		case "serve":
			args = args[1:] // fall through to flag parsing below
		}
	}

	opts, err := parseServeFlags(args)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := server.New(ctx, opts)
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if err := srv.Start(); err != nil {
		return fmt.Errorf("start: %w", err)
	}

	slog.Info("cinc-collector started", "version", version, "addr", srv.Addr().String())
	if opts.StatsPassword == "" {
		slog.Info("stats: GET /_stats is off; set CINC_COLLECTOR_STATS_PASSWORD to turn it on")
	}

	<-ctx.Done()
	slog.Info("shutting down")

	srv.Drain()
	if opts.ShutdownDelay > 0 {
		time.Sleep(opts.ShutdownDelay)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), opts.ShutdownTimeout)
	defer cancel()
	return srv.Stop(shutdownCtx)
}

func parseServeFlags(args []string) (server.Options, error) {
	fs := flag.NewFlagSet("cinc-collector", flag.ContinueOnError)

	listenAddr := fs.String("listen-addr", envOr("CINC_COLLECTOR_LISTEN_ADDR", ":8891"), "address to listen on")
	tlsCert := fs.String("tls-cert", envOr("CINC_COLLECTOR_TLS_CERT", ""), "TLS certificate file (enables TLS with -tls-key)")
	tlsKey := fs.String("tls-key", envOr("CINC_COLLECTOR_TLS_KEY", ""), "TLS key file (enables TLS with -tls-cert)")
	dbDSN := dbDSNFlag(fs)
	dbMaxConns := fs.Int("db-max-conns", 10, "maximum database connections")
	profileStorage := fs.String("profile-storage", envOr("CINC_COLLECTOR_PROFILE_STORAGE", "local"), `blob storage backend for InSpec profiles: "local" or "s3"`)
	profileStoragePath := fs.String("profile-storage-path", envOr("CINC_COLLECTOR_PROFILE_STORAGE_PATH", "./data/profiles"), "local backend: directory to store profile tarballs in")
	s3Bucket := fs.String("s3-bucket", envOr("CINC_COLLECTOR_S3_BUCKET", ""), "s3 backend: bucket name")
	s3Endpoint := fs.String("s3-endpoint", envOr("CINC_COLLECTOR_S3_ENDPOINT", ""), "s3 backend: custom endpoint (for MinIO)")
	s3Region := fs.String("s3-region", envOr("CINC_COLLECTOR_S3_REGION", ""), "s3 backend: region")
	statsUser := fs.String("stats-user", envOr("CINC_COLLECTOR_STATS_USER", ""), "username for GET /_stats basic auth")
	bodyLimit := fs.Int64("body-limit", 64<<20, "maximum request body size in bytes")
	shutdownDelay := fs.Duration("shutdown-delay", 0, "delay between draining and shutting down, for load balancers to notice")
	shutdownTimeout := fs.Duration("shutdown-timeout", 30*time.Second, "time allowed for in-flight requests to finish during shutdown")
	retentionInterval := fs.String("retention-interval", envOr("CINC_COLLECTOR_RETENTION_INTERVAL", "1h"), "how often to prune reports under each org's retention settings, a Go duration (0 turns pruning off)")

	if err := fs.Parse(args); err != nil {
		return server.Options{}, err
	}

	// Kept off the flag default and --help output deliberately, matching
	// cinc-server-ng's handling of its own data-collector token: a secret
	// should never show up in --help, nor need to appear on the command
	// line where `ps` could see it.
	statsPassword := os.Getenv("CINC_COLLECTOR_STATS_PASSWORD")

	*dbDSN = dsnOrEnv(*dbDSN)
	if *dbDSN == "" {
		return server.Options{}, fmt.Errorf("-db-dsn (or CINC_COLLECTOR_DB_DSN) is required")
	}
	interval, err := time.ParseDuration(*retentionInterval)
	if err != nil || interval < 0 {
		return server.Options{}, fmt.Errorf("-retention-interval (or CINC_COLLECTOR_RETENTION_INTERVAL) %q: want a Go duration such as 1h or 30m, or 0 to turn pruning off", *retentionInterval)
	}

	return server.Options{
		ListenAddr:  *listenAddr,
		TLSCertFile: *tlsCert,
		TLSKeyFile:  *tlsKey,
		DB: server.DBOptions{
			DSN:      *dbDSN,
			MaxConns: int32(*dbMaxConns),
		},
		Storage: server.StorageOptions{
			Backend:    *profileStorage,
			LocalPath:  *profileStoragePath,
			S3Bucket:   *s3Bucket,
			S3Endpoint: *s3Endpoint,
			S3Region:   *s3Region,
		},
		StatsUser:         *statsUser,
		StatsPassword:     statsPassword,
		BodyLimit:         *bodyLimit,
		ShutdownDelay:     *shutdownDelay,
		ShutdownTimeout:   *shutdownTimeout,
		RetentionInterval: interval,
	}, nil
}

func runHealthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	addr := fs.String("addr", "http://localhost:8891/_status", "address to probe")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return probeStatus(*addr)
}

func runMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dsn := dbDSNFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	*dsn = dsnOrEnv(*dsn)
	if *dsn == "" {
		return fmt.Errorf("-db-dsn (or CINC_COLLECTOR_DB_DSN) is required")
	}
	return store.Migrate(*dsn)
}

func runToken(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cinc-collector token <create|update|list|revoke> [flags]")
	}

	fs := flag.NewFlagSet("token", flag.ContinueOnError)
	dsn := dbDSNFlag(fs)
	name := fs.String("name", "", "key name")
	org := fs.String("org", "", "the key's home org: every request it makes is scoped to it (required for create; filters list)")
	preset := fs.String("preset", "", "permissions preset: "+strings.Join(auth.PresetNames, ", "))
	namespaces := fs.String("namespaces", "", "comma-separated namespaces for the publisher preset, or * for all")
	permissions := fs.String("permissions", "", `explicit permissions instead of a preset, e.g. "reports:read; profiles:write=security,app"`)
	expires := fs.String("expires", "", "when the key stops working: a number of days (90d), a duration (720h), or a date (2027-06-30); default never")
	description := fs.String("description", "", "what the key is for")
	sub, rest := args[0], args[1:]
	if err := fs.Parse(rest); err != nil {
		return err
	}
	*dsn = dsnOrEnv(*dsn)
	if *dsn == "" {
		return fmt.Errorf("-db-dsn (or CINC_COLLECTOR_DB_DSN) is required")
	}

	ctx := context.Background()
	db, err := store.Open(ctx, *dsn, 2)
	if err != nil {
		return err
	}
	defer db.Close()
	tokens := store.NewTokenStore(db)
	nsStore := store.NewNamespaceStore(db)

	switch sub {
	case "create":
		if *org == "" {
			return fmt.Errorf("-org is required")
		}
		if *name == "" {
			*name = randomName()
		}
		grants, err := grantsFromFlags(*preset, *namespaces, *permissions)
		if err != nil {
			return err
		}
		if err := checkNamespacesExist(ctx, nsStore, *org, grants); err != nil {
			return err
		}
		expiresAt, err := parseExpiry(*expires, time.Now())
		if err != nil {
			return err
		}
		token, info, err := tokens.Create(ctx, store.TokenSpec{
			Name: *name, Org: *org, Grants: grants, ExpiresAt: expiresAt,
			Description: *description, CreatedBy: "cli",
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("a key named %q already exists", *name)
			}
			return err
		}
		// Showing the new key once, on the operator's own terminal, is what
		// `token create` is for; only its hash is stored. nogrep: go-cleartext-storage
		fmt.Printf("created key %q in org %s: %s\n", info.Name, info.Org, token)
		fmt.Printf("permissions: %s\n", info.Permissions)
		if info.ExpiresAt != nil {
			fmt.Printf("expires: %s\n", info.ExpiresAt.UTC().Format(time.RFC3339))
		}
		fmt.Println("(this value is shown once; store it now)")
		return nil
	case "update":
		if *name == "" {
			return fmt.Errorf("-name is required")
		}
		key, err := tokens.GetByName(ctx, *name)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("no key named %q", *name)
		}
		if err != nil {
			return err
		}
		grants, err := grantsFromFlags(*preset, *namespaces, *permissions)
		if err != nil {
			return err
		}
		if key.Org != "" {
			if err := checkNamespacesExist(ctx, nsStore, key.Org, grants); err != nil {
				return err
			}
		}
		if err := tokens.SetGrants(ctx, *name, grants); err != nil {
			return err
		}
		fmt.Printf("key %q now has: %s\n", *name, grants.Normalize())
		return nil
	case "list":
		list, err := tokens.List(ctx, *org)
		if err != nil {
			return err
		}
		now := time.Now()
		for _, t := range list {
			status := "active"
			switch {
			case t.RevokedAt != nil:
				status = "revoked"
			case t.ExpiresAt != nil && !now.Before(*t.ExpiresAt):
				status = "expired"
			}
			exp := "never"
			if t.ExpiresAt != nil {
				exp = t.ExpiresAt.UTC().Format(time.RFC3339)
			}
			fmt.Printf("%s\t%s\torg=%s\t%s\texpires=%s\tcreated=%s\tpermissions=%s\n",
				t.ID, t.Name, t.Org, status, exp, t.CreatedAt.Format(time.RFC3339), t.Permissions)
		}
		return nil
	case "revoke":
		if *name == "" {
			return fmt.Errorf("-name is required")
		}
		return tokens.Revoke(ctx, *name)
	default:
		return fmt.Errorf("unknown token subcommand %q", sub)
	}
}

// grantsFromFlags resolves -preset/-namespaces or -permissions to
// validated grants.
func grantsFromFlags(preset, namespaces, permissions string) (auth.Grants, error) {
	var ns []string
	for _, n := range strings.Split(namespaces, ",") {
		if n = strings.TrimSpace(n); n != "" {
			ns = append(ns, n)
		}
	}
	switch {
	case preset != "" && permissions != "":
		return nil, fmt.Errorf("give -preset or -permissions, not both")
	case preset != "":
		return auth.Preset(preset, ns)
	case permissions != "":
		if len(ns) > 0 {
			return nil, fmt.Errorf("-namespaces goes with -preset publisher; put an explicit permission's namespaces after '='")
		}
		return auth.ParsePermissions(permissions)
	}
	return nil, fmt.Errorf("give -preset (%s) or -permissions", strings.Join(auth.PresetNames, ", "))
}

// checkNamespacesExist reports the first namespace grants name that org
// doesn't have.
func checkNamespacesExist(ctx context.Context, namespaces *store.NamespaceStore, org string, grants auth.Grants) error {
	for _, gr := range grants {
		for _, ns := range gr.Namespaces {
			if ns == auth.AllNamespaces {
				continue
			}
			if _, err := namespaces.Get(ctx, org, ns); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("org %s has no namespace %q; create it with `cinc-collector namespace create`", org, ns)
				}
				return err
			}
		}
	}
	return nil
}

// parseExpiry reads -expires: empty (never), a number of days ("90d"), a Go
// duration ("720h"), or a date or timestamp ("2027-06-30",
// "2027-06-30T12:00:00Z"). The result must be after now.
func parseExpiry(s string, now time.Time) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	var t time.Time
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("-expires %q: want a positive number of days, like 90d", s)
		}
		t = now.AddDate(0, 0, n)
	} else if d, err := time.ParseDuration(s); err == nil {
		t = now.Add(d)
	} else if d, err := time.Parse("2006-01-02", s); err == nil {
		t = d
	} else if d, err := time.Parse(time.RFC3339, s); err == nil {
		t = d
	} else {
		return nil, fmt.Errorf("-expires %q: want 90d, 720h, 2027-06-30, or an RFC 3339 time", s)
	}
	if !t.After(now) {
		return nil, fmt.Errorf("-expires %q is not in the future", s)
	}
	t = t.UTC()
	return &t, nil
}

func runNamespace(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cinc-collector namespace <create|list|delete> -org <org> [flags]")
	}
	fs := flag.NewFlagSet("namespace", flag.ContinueOnError)
	dsn := dbDSNFlag(fs)
	org := fs.String("org", "", "the org the namespace belongs to (required)")
	name := fs.String("name", "", "namespace name: lowercase letters, digits, '_', '.' or '-'")
	description := fs.String("description", "", "what the namespace is for")
	sub, rest := args[0], args[1:]
	if err := fs.Parse(rest); err != nil {
		return err
	}
	*dsn = dsnOrEnv(*dsn)
	if *dsn == "" {
		return fmt.Errorf("-db-dsn (or CINC_COLLECTOR_DB_DSN) is required")
	}
	if *org == "" {
		return fmt.Errorf("-org is required")
	}

	ctx := context.Background()
	db, err := store.Open(ctx, *dsn, 2)
	if err != nil {
		return err
	}
	defer db.Close()
	namespaces := store.NewNamespaceStore(db)

	switch sub {
	case "create":
		if !auth.ValidNamespaceName(*name) {
			return fmt.Errorf("-name %q: use 1 to 63 lowercase letters, digits, '_', '.' or '-', starting with a letter or digit", *name)
		}
		n, err := namespaces.Create(ctx, store.Namespace{Org: *org, Name: *name, Description: *description, CreatedBy: "cli"})
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("org %s already has a namespace %q", *org, *name)
		}
		if err != nil {
			return err
		}
		fmt.Printf("created namespace %q in org %s\n", n.Name, n.Org)
		return nil
	case "list":
		list, err := namespaces.List(ctx, *org)
		if err != nil {
			return err
		}
		for _, n := range list {
			fmt.Printf("%s\t%s\tcreated=%s\t%s\n", n.Name, n.Description, n.CreatedAt.Format(time.RFC3339), n.CreatedBy)
		}
		return nil
	case "delete":
		switch err := namespaces.Delete(ctx, *org, *name); {
		case errors.Is(err, store.ErrNotFound):
			return fmt.Errorf("org %s has no namespace %q", *org, *name)
		case errors.Is(err, store.ErrNotEmpty):
			return fmt.Errorf("namespace %q still holds profiles; delete them first", *name)
		default:
			return err
		}
	default:
		return fmt.Errorf("unknown namespace subcommand %q", sub)
	}
}

func runRetention(args []string, out io.Writer) error {
	const usage = "usage: cinc-collector retention <show|set|prune> -org <org> [flags]"
	if len(args) == 0 {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet("retention", flag.ContinueOnError)
	dsn := dbDSNFlag(fs)
	org := fs.String("org", "", "the org whose report retention to show, set, or apply (required)")
	convKeep := fs.Int("converge-keep", 0, fmt.Sprintf("set: converge runs to keep per node, newest first (0 to %d, 0 is no limit)", retention.MaxKeepPerNode))
	convAge := fs.Int("converge-max-age-days", 0, fmt.Sprintf("set: delete converge runs older than this many days (0 to %d, 0 is no limit)", retention.MaxAgeDays))
	rawMessages := fs.String("raw-messages", "", `set: which converge runs keep their raw message: "all", "latest" (each node's newest) or "none"`)
	convResources := fs.String("converge-resources", "", `set: which resources converge runs keep: "all", or "changed" (only those updated or failed; the pruner trims runs already stored too, and switching back to "all" restores nothing). The raw message keeps every resource, so "changed" saves real space only with -raw-messages latest or none`)
	compKeep := fs.Int("compliance-keep", 0, fmt.Sprintf("set: compliance reports to keep per node, newest first (0 to %d, 0 is no limit)", retention.MaxKeepPerNode))
	compAge := fs.Int("compliance-max-age-days", 0, fmt.Sprintf("set: delete compliance reports older than this many days (0 to %d, 0 is no limit)", retention.MaxAgeDays))
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "%s\n\n"+
			"  show   print the org's settings and its last prune\n"+
			"  set    change the settings given by flags; the rest keep their values\n"+
			"  prune  apply the org's settings now, and print what was deleted, cleared and trimmed\n\n", usage)
		fs.PrintDefaults()
	}
	sub, rest := args[0], args[1:]
	if strings.HasPrefix(sub, "-") {
		// No subcommand: parse what's there, so -h prints the usage.
		sub, rest = "", args
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if sub == "" {
		return errors.New(usage)
	}
	*dsn = dsnOrEnv(*dsn)
	if *dsn == "" {
		return fmt.Errorf("-db-dsn (or CINC_COLLECTOR_DB_DSN) is required")
	}
	if *org == "" {
		return fmt.Errorf("-org is required")
	}
	if sub != "show" && sub != "set" && sub != "prune" {
		return fmt.Errorf("unknown retention subcommand %q; %s", sub, usage)
	}
	// apply sets the values given by flags on s, leaving the rest as they
	// are, and reports how many it set.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	apply := func(s *store.RetentionSettings) (n int) {
		for name, set := range map[string]func(){
			"converge-keep":           func() { s.ConvergeRuns.KeepPerNode = *convKeep },
			"converge-max-age-days":   func() { s.ConvergeRuns.MaxAgeDays = *convAge },
			"raw-messages":            func() { s.ConvergeRuns.RawMessages = *rawMessages },
			"converge-resources":      func() { s.ConvergeRuns.Resources = *convResources },
			"compliance-keep":         func() { s.ComplianceReports.KeepPerNode = *compKeep },
			"compliance-max-age-days": func() { s.ComplianceReports.MaxAgeDays = *compAge },
		} {
			if given[name] {
				set()
				n++
			}
		}
		return n
	}
	// Check the flags before connecting: on the defaults, which are valid,
	// any error is a flag's.
	probe := store.DefaultRetention(*org)
	switch n := apply(&probe); {
	case sub != "set" && n > 0:
		return errors.New("-converge-keep, -converge-max-age-days, -raw-messages, -converge-resources, -compliance-keep and -compliance-max-age-days go with `retention set`")
	case sub == "set" && n == 0:
		return errors.New("nothing to set: give at least one of -converge-keep, -converge-max-age-days, -raw-messages, -converge-resources, -compliance-keep, -compliance-max-age-days")
	}
	if err := retention.Validate(probe.ConvergeRuns, probe.ComplianceReports); err != nil {
		return err
	}

	ctx := context.Background()
	db, err := store.Open(ctx, *dsn, 2)
	if err != nil {
		return err
	}
	defer db.Close()
	settings := store.NewRetentionStore(db)

	current, err := settings.Get(ctx, *org)
	if err != nil {
		return err
	}
	switch sub {
	case "show":
		printRetention(out, current)
		return nil
	case "set":
		apply(&current)
		conv, comp := current.ConvergeRuns, current.ComplianceReports
		if err := retention.Validate(conv, comp); err != nil {
			return err
		}
		saved, err := settings.Put(ctx, *org, conv, comp, "cli")
		if err != nil {
			return err
		}
		printRetention(out, saved)
		return nil
	default: // prune
		if current.UpdatedAt == nil {
			_, _ = fmt.Fprintf(out, "org %s has no retention settings, so it keeps everything; nothing to prune\n", *org)
			return nil
		}
		res := retention.NewPruner(settings, retention.PrunerOptions{}).PruneOrg(ctx, current)
		_, _ = fmt.Fprintf(out, "pruned org %s: deleted %d converge runs and %d compliance reports, cleared %d raw messages, trimmed the resources of %d runs\n",
			*org, res.ConvergeRunsDeleted, res.ComplianceReportsDeleted, res.RawMessagesCleared, res.ResourcesTrimmed)
		if res.Error != "" {
			return fmt.Errorf("prune stopped early: %s", res.Error)
		}
		return nil
	}
}

// printRetention writes s for `retention show` and `retention set`.
func printRetention(out io.Writer, s store.RetentionSettings) {
	c, r := s.ConvergeRuns, s.ComplianceReports
	_, _ = fmt.Fprintf(out, "org: %s\n", s.Org)
	_, _ = fmt.Fprintf(out, "converge_runs: keep_per_node=%d max_age_days=%d raw_messages=%s resources=%s\n", c.KeepPerNode, c.MaxAgeDays, c.RawMessages, c.Resources)
	_, _ = fmt.Fprintf(out, "compliance_reports: keep_per_node=%d max_age_days=%d\n", r.KeepPerNode, r.MaxAgeDays)
	if s.UpdatedAt == nil {
		_, _ = fmt.Fprintln(out, "updated: never (the defaults: keep everything)")
	} else {
		_, _ = fmt.Fprintf(out, "updated: %s by %s\n", s.UpdatedAt.Format(time.RFC3339), s.UpdatedBy)
	}
	if p := s.LastPrune; p == nil {
		_, _ = fmt.Fprintln(out, "last_prune: never")
	} else {
		_, _ = fmt.Fprintf(out, "last_prune: %s converge_runs_deleted=%d compliance_reports_deleted=%d raw_messages_cleared=%d resources_trimmed=%d",
			p.At.Format(time.RFC3339), p.ConvergeRunsDeleted, p.ComplianceReportsDeleted, p.RawMessagesCleared, p.ResourcesTrimmed)
		if p.Error != "" {
			_, _ = fmt.Fprintf(out, " error=%q", p.Error)
		}
		_, _ = fmt.Fprintln(out)
	}
}

func randomName() string {
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return "token-" + hex.EncodeToString(buf)
}

// dbDSNFlag registers -db-dsn with no default. The connection string carries
// the database password, and a flag default is printed in the usage text for
// -h and for every flag-parse error, so CINC_COLLECTOR_DB_DSN is applied after
// parsing, by dsnOrEnv, instead.
func dbDSNFlag(fs *flag.FlagSet) *string {
	return fs.String("db-dsn", "", "SereneDB connection string (Postgres wire protocol); or CINC_COLLECTOR_DB_DSN")
}

// dsnOrEnv returns the -db-dsn value, or CINC_COLLECTOR_DB_DSN when the flag
// wasn't given.
func dsnOrEnv(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	return os.Getenv("CINC_COLLECTOR_DB_DSN")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
