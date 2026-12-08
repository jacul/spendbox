package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
	"spendbox/internal/auth"
	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/ingest"
	"spendbox/internal/llm"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
	"spendbox/internal/updater"
	"spendbox/internal/web"
)

// Version is overridden at build time via -ldflags "-X main.Version=v0.1.0".
var Version = "v0.1.0-dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	switch sub {
	case "serve":
		cmdServe(args)
	case "scan":
		cmdScan(args)
	case "categorize":
		cmdCategorize(args)
	case "dry-run":
		cmdDryRun(args)
	case "learn-parser":
		cmdLearnParser(args)
	case "redact":
		cmdRedact(args)
	case "export-training-data":
		cmdExportTrainingData(args)
	case "update":
		cmdUpdate(args)
	case "apply-update":
		cmdApplyUpdate(args)
	case "rollback":
		cmdRollback(args)
	case "internal-update-op":
		cmdInternalUpdateOp(args)
	case "hash-password":
		cmdHashPassword(args)
	case "demo":
		cmdDemo(args)
	case "version", "-v", "--version":
		fmt.Println(Version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Print(`SpendBox — Self-Hosted PDF Bank Statement Analyzer

Usage:
  spendbox serve        [-config path] [-data dir] [-listen addr]   Run Web UI + Inbox scanner
  spendbox scan         [-config path] [-data dir]                  Run one Inbox scan pass
  spendbox categorize   [-config path] [-data dir] [-clear-llm]     Classify uncategorized merchants via local LLM
  spendbox dry-run      [-config path] [-data dir] [-llm-url url] [-llm-model m] [-profile p] [-show-tx] <file.pdf>
  spendbox learn-parser [-config path] [-data dir] [-llm-url url] [-llm-model m] [-save] <file.pdf> Synthesize & verify YAML parser via LLM
  spendbox redact       [-scrub a,b] [-scrub-file path] [-max-tx N] <file.pdf> Output privacy-scrubbed layout text
  spendbox export-training-data [-config path] [-data dir] -out <dir> [-holdout-months 2] Export verified JSONL for local LoRA
  spendbox update        [-config path] [-data dir] [-version vX.Y.Z] [-force] Human-triggered update
  spendbox apply-update  [-config path] [-data dir]                           Apply queued Web UI update (systemd)
  spendbox rollback      [-config path] [-data dir]                           Restore previous binary (.prev)
  spendbox hash-password                                                      Hash a password for SPENDBOX_AUTH_HASH
  spendbox demo          [-data dir] [-listen addr]                           Synthetic PDF preview server
  spendbox version                                                  Print version
`)
}

func loadRuntime(cfgPath, dataDir string) (*config.Config, *store.Store, *pdf.Registry, *ingest.Service, *updater.Manager) {
	if dataDir == "" {
		dataDir = "/data/finance"
	}
	cfg, err := config.Load(cfgPath, dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	st, err := store.Open(cfg.DataDir, cfg.MaxBackups)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	reg, err := pdf.NewRegistry(nil)
	if err != nil {
		log.Fatalf("init parser registry: %v", err)
	}
	// Load locally learned parser profiles (config/parsers.yaml) first, then explicit config.yaml profiles
	// so admin-authored profiles in config.yaml always take precedence over auto-learned ones.
	for _, pc := range st.Parsers() {
		p, err := pdf.NewDeclarativeProfile(pc)
		if err != nil {
			log.Printf("warning: skipping invalid learned parser profile %q: %v", pc.Name, err)
			continue
		}
		reg.Register(p)
	}
	for _, pc := range cfg.ParserProfiles {
		p, err := pdf.NewDeclarativeProfile(pc)
		if err != nil {
			log.Fatalf("custom parser profile %q: %v", pc.Name, err)
		}
		reg.Register(p)
	}
	var llmClient *llm.Client
	if cfg.LLM.Enabled() {
		llmClient = llm.NewClient(cfg.LLM)
		llmProf := llm.NewProfile(llmClient)
		llmProf.SetProgressWriter(os.Stderr)
		reg.Register(llmProf)
	}
	ing, err := ingest.New(cfg, st, reg)
	if err != nil {
		log.Fatalf("init ingester: %v", err)
	}
	if llmClient != nil {
		ing.SetClassifier(llm.NewClassifier(llmClient))
		if cfg.LLM.FallbackParse {
			ing.SetSynthesizer(llm.NewSynthesizer(llmClient))
		}
	}
	upd := updater.New(Version, cfg.Update, cfg.DataDir)
	return cfg, st, reg, ing, upd
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	listen := fs.String("listen", "", "override listen address")
	_ = fs.Parse(args)

	cfg, st, _, ing, upd := loadRuntime(*cfgPath, *dataDir)
	if *listen != "" {
		cfg.ListenAddr = *listen
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ing.SetBackgroundContext(ctx)

	// Run initial scan + periodic Inbox scanner in the background so the Web UI and /healthz bind immediately.
	go func() {
		sum := ing.ScanOnce(ctx)
		log.Printf("initial scan: scanned=%d ingested=%d needs_review=%d skipped=%d", sum.Scanned, sum.Ingested, sum.NeedsReview, sum.Skipped)
		if cfg.ScanIntervalSec <= 0 {
			return
		}
		tk := time.NewTicker(time.Duration(cfg.ScanIntervalSec) * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				s := ing.ScanOnce(ctx)
				if s.Ingested > 0 || s.NeedsReview > 0 {
					log.Printf("inbox scan: ingested=%d needs_review=%d", s.Ingested, s.NeedsReview)
				}
			}
		}
	}()

	// Periodic read-only GitHub release check (banner only — never auto-installs)
	if cfg.Update.GitHubRepo != "" && cfg.Update.CheckInterval > 0 {
		go func() {
			_, _ = upd.Check(ctx)
			tk := time.NewTicker(time.Duration(cfg.Update.CheckInterval) * time.Minute)
			defer tk.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
					_, _ = upd.Check(ctx)
				}
			}
		}()
	}

	webOpts := web.Options{
		PasswordHash:  os.Getenv("SPENDBOX_AUTH_HASH"),
		InternalToken: os.Getenv("SPENDBOX_INTERNAL_TOKEN"),
	}
	if strings.TrimSpace(webOpts.PasswordHash) == "" {
		if !isLoopbackListen(cfg.ListenAddr) {
			log.Fatalf("refusing to serve financial data without authentication on %s: set SPENDBOX_AUTH_HASH (spendbox hash-password) or listen on 127.0.0.1", cfg.ListenAddr)
		}
		log.Printf("WARNING: SPENDBOX_AUTH_HASH is not set; Web UI authentication is disabled (loopback only)")
	}
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           web.New(Version, st, categorizer.New(), ing, upd, webOpts),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: POST /api/scan legitimately runs for minutes when the LLM fallback parses.
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("SpendBox %s listening on http://%s (data=%s sync=%s)", Version, cfg.ListenAddr, cfg.DataDir, cfg.SyncDir)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}

func cmdScan(args []string) {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	_ = fs.Parse(args)

	_, _, _, ing, _ := loadRuntime(*cfgPath, *dataDir)
	sum := ing.ScanOnce(context.Background())
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(sum)
}

func cmdCategorize(args []string) {
	fs := flag.NewFlagSet("categorize", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	clearLLM := fs.Bool("clear-llm", false, "snapshot backup and remove all source=llm rules before classifying")
	noClassify := fs.Bool("no-classify", false, "only clear source=llm rules without calling the LLM")
	_ = fs.Parse(args)

	cfg, st, _, ing, _ := loadRuntime(*cfgPath, *dataDir)
	cleared := 0
	if *clearLLM {
		if _, err := st.CreateBackup("clear-llm-rules"); err != nil {
			log.Fatalf("backup before clearing llm rules: %v", err)
		}
		var err error
		cleared, err = st.ClearLLMRules()
		if err != nil {
			log.Fatalf("clear llm rules: %v", err)
		}
	}
	evaluated, added := 0, 0
	if !*noClassify && cfg.LLM.Enabled() {
		var err error
		evaluated, added, err = ing.AutoCategorizeUncategorized(context.Background())
		if err != nil {
			log.Fatalf("auto-categorize failed after %d rule(s): %v", added, err)
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]int{
		"cleared_llm_rules":   cleared,
		"merchants_evaluated": evaluated,
		"rules_added":         added,
	})
}

func cmdDryRun(args []string) {
	fs := flag.NewFlagSet("dry-run", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "", "data directory (defaults to /data/finance if present, else ephemeral temp dir)")
	llmURL := fs.String("llm-url", "", "override local LLM OpenAI-compatible base URL (e.g. http://127.0.0.1:11434/v1)")
	llmModel := fs.String("llm-model", "", "override local LLM model name (e.g. qwen3.5:9b)")
	profile := fs.String("profile", "", "force parser profile (e.g. llm)")
	think := fs.Bool("think", false, "enable model thinking on first pass")
	showTx := fs.Bool("show-tx", false, "print extracted transactions locally for verification")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		log.Fatal("usage: spendbox dry-run [-config path] [-data dir] [-llm-url url] [-llm-model model] [-profile llm] [-show-tx] <file.pdf>")
	}
	if *dataDir == "" {
		if _, err := os.Stat("/data/finance"); err == nil {
			*dataDir = "/data/finance"
		} else {
			tmpDir, err := os.MkdirTemp("", "spendbox-dryrun-*")
			if err != nil {
				log.Fatalf("create temp dry-run dir: %v", err)
			}
			defer os.RemoveAll(tmpDir)
			*dataDir = tmpDir
		}
	}
	if *llmURL != "" {
		_ = os.Setenv("SPENDBOX_LLM_URL", *llmURL)
	}
	if *llmModel != "" {
		_ = os.Setenv("SPENDBOX_LLM_MODEL", *llmModel)
	}
	cfg, st, reg, ing, _ := loadRuntime(*cfgPath, *dataDir)
	if *think && cfg.LLM.Enabled() {
		cfg.LLM.Think = true
		client := llm.NewClient(cfg.LLM)
		llmProf := llm.NewProfile(client)
		llmProf.SetProgressWriter(os.Stderr)
		reg.Register(llmProf)
		ing, _ = ingest.New(cfg, st, reg)
	}
	start := time.Now()
	parsed, err := ing.DryRunWithProfile(context.Background(), fs.Arg(0), *profile)
	if err != nil {
		log.Fatalf("dry-run failed: %v", err)
	}
	elapsed := time.Since(start).Round(10 * time.Millisecond)
	fmt.Printf("Account:        %s (%s, type=%s, last4=%s)\n", parsed.Account.Name, parsed.Account.Slug, parsed.Account.Type, parsed.Account.Last4)
	fmt.Printf("Statement:      %s (closed %s)\n", parsed.StatementMonth, parsed.ClosingDate)
	fmt.Printf("Transactions:   %d (elapsed %s)\n", len(parsed.Transactions), elapsed)
	fmt.Printf("Parsed Debits:  %s\n", pdf.FormatCents(parsed.Reconciliation.ParsedDebitsCents))
	fmt.Printf("Parsed Credits: %s\n", pdf.FormatCents(parsed.Reconciliation.ParsedCreditsCents))
	fmt.Printf("Control Totals: beg=%s end=%s debits=%s credits=%s\n",
		fmtOptCents(parsed.Totals.BeginningBalanceCents),
		fmtOptCents(parsed.Totals.EndingBalanceCents),
		fmtOptCents(parsed.Totals.TotalDebitsCents),
		fmtOptCents(parsed.Totals.TotalCreditsCents),
	)
	fmt.Printf("Reconciliation: passed=%v (%s)\n", parsed.Reconciliation.Passed, parsed.Reconciliation.Message)
	if *showTx {
		fmt.Println("\nTransactions:")
		for _, tx := range parsed.Transactions {
			fmt.Printf("  %s  %-48s  %12s\n", tx.Date, tx.Description, pdf.FormatSignedCents(tx.AmountCents))
		}
	}
	if !parsed.Reconciliation.Passed {
		os.Exit(1)
	}
}

func cmdLearnParser(args []string) {
	fs := flag.NewFlagSet("learn-parser", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "", "data directory (defaults to /data/finance if present, else ephemeral temp dir)")
	llmURL := fs.String("llm-url", "", "override local LLM OpenAI-compatible base URL")
	llmModel := fs.String("llm-model", "", "override local LLM model name")
	save := fs.Bool("save", false, "persist verified parser to config/parsers.yaml and bind account")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		log.Fatal("usage: spendbox learn-parser [-config path] [-data dir] [-llm-url url] [-llm-model m] [-save] <file.pdf>")
	}
	if *dataDir == "" {
		if _, err := os.Stat("/data/finance"); err == nil {
			*dataDir = "/data/finance"
		} else {
			tmpDir, err := os.MkdirTemp("", "spendbox-learn-*")
			if err != nil {
				log.Fatalf("create temp dir: %v", err)
			}
			defer os.RemoveAll(tmpDir)
			*dataDir = tmpDir
		}
	}
	if *llmURL != "" {
		_ = os.Setenv("SPENDBOX_LLM_URL", *llmURL)
	}
	if *llmModel != "" {
		_ = os.Setenv("SPENDBOX_LLM_MODEL", *llmModel)
	}
	cfg, st, reg, ing, _ := loadRuntime(*cfgPath, *dataDir)
	if !cfg.LLM.Enabled() {
		log.Fatal("local LLM not configured: set llm.base_url + llm.model or pass -llm-url and -llm-model")
	}
	if !cfg.LLM.FallbackParse {
		cfg.LLM.FallbackParse = true
		ing.SetSynthesizer(llm.NewSynthesizer(llm.NewClient(cfg.LLM)))
		_ = st
		_ = reg
	}
	start := time.Now()
	pc, parsed, err := ing.LearnParserFromPDF(context.Background(), fs.Arg(0), *save)
	if err != nil {
		log.Fatalf("learn-parser failed: %v", err)
	}
	elapsed := time.Since(start).Round(10 * time.Millisecond)
	fmt.Fprintf(os.Stderr, "Verified declarative parser %q (%d transactions, penny-exact) in %s (saved=%v)\n",
		pc.Name, len(parsed.Transactions), elapsed, *save)
	raw, _ := yaml.Marshal(pc)
	fmt.Print(string(raw))
}

func fmtOptCents(p *int64) string {
	if p == nil {
		return "n/a"
	}
	return pdf.FormatCents(*p)
}

func cmdRedact(args []string) {
	fs := flag.NewFlagSet("redact", flag.ExitOnError)
	pdfBin := fs.String("pdftotext", "pdftotext", "path to pdftotext binary")
	scrub := fs.String("scrub", "", "comma-separated personal terms to redact (name, address, account number, etc.)")
	scrubFile := fs.String("scrub-file", "", "path to file containing one sensitive term per line to redact")
	maxTx := fs.Int("max-tx", 0, "max transaction rows to keep per section (0 = keep all)")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		log.Fatal("usage: spendbox redact [-scrub a,b] [-scrub-file path] [-max-tx N] <file.pdf>")
	}
	var terms []string
	if *scrub != "" {
		for _, part := range strings.Split(*scrub, ",") {
			if t := strings.TrimSpace(part); t != "" {
				terms = append(terms, t)
			}
		}
	}
	if *scrubFile != "" {
		raw, err := os.ReadFile(*scrubFile)
		if err != nil {
			log.Fatalf("read scrub-file %s: %v", *scrubFile, err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			t := strings.TrimSpace(line)
			if t != "" && !strings.HasPrefix(t, "#") {
				terms = append(terms, t)
			}
		}
	}
	ext := pdf.NewExtractor(*pdfBin)
	layout, err := ext.ExtractLayout(context.Background(), fs.Arg(0))
	if err != nil {
		log.Fatalf("extract failed: %v", err)
	}
	fmt.Print(pdf.RedactLayoutWithOptions(layout, pdf.RedactOptions{
		ScrubTerms:      terms,
		MaxTxPerSection: *maxTx,
	}))
}

func cmdExportTrainingData(args []string) {
	fs := flag.NewFlagSet("export-training-data", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory containing parsed/, raw/, config/, state/")
	outDir := fs.String("out", "", "output directory for train.jsonl, valid.jsonl, and holdout-pdfs.txt")
	holdout := fs.Int("holdout-months", 2, "newest N statement months reserved for validation & holdout eval")
	_ = fs.Parse(args)
	if *outDir == "" {
		log.Fatal("usage: spendbox export-training-data [-data dir] -out <dir> [-holdout-months 2]")
	}
	cfg, st, _, _, _ := loadRuntime(*cfgPath, *dataDir)
	sum, err := llm.ExportTrainingData(context.Background(), st, llm.TrainingExportOptions{
		OutDir:        *outDir,
		PDFToTextBin:  cfg.PDFToTextBin,
		HoldoutMonths: *holdout,
	})
	if err != nil {
		log.Fatalf("export-training-data failed: %v", err)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(sum)
}

func cmdUpdate(args []string) {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	ver := fs.String("version", "", "target release tag (default: latest)")
	force := fs.Bool("force", false, "allow re-installing or downgrading to an older version")
	_ = fs.Parse(args)

	upd := loadUpdaterOnly(*cfgPath, *dataDir)
	if err := upd.ApplyUpdate(context.Background(), *ver, *force); err != nil {
		log.Fatalf("update failed: %v", err)
	}
	fmt.Println("Update succeeded.")
}

func cmdHashPassword(args []string) {
	var pw string
	if len(args) > 0 && args[0] != "-stdin" {
		pw = args[0]
	} else {
		if fi, err := os.Stdin.Stat(); err == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
			fmt.Fprint(os.Stderr, "Enter password (min 8 chars): ")
		}
		sc := bufio.NewScanner(os.Stdin)
		if !sc.Scan() {
			log.Fatalf("read password: %v", sc.Err())
		}
		pw = strings.TrimRight(sc.Text(), "\r\n")
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		log.Fatalf("hash password: %v", err)
	}
	fmt.Println(hash)
}

func cmdApplyUpdate(args []string) {
	fs := flag.NewFlagSet("apply-update", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	_ = fs.Parse(args)

	// Runs as root: load only config (root-owned), never the DataDir store/ingester.
	upd := loadUpdaterOnly(*cfgPath, *dataDir)
	if err := upd.ApplyQueuedRequest(context.Background()); err != nil {
		log.Fatalf("apply-update failed: %v", err)
	}
	fmt.Println("Queued update applied successfully.")
}

func cmdRollback(args []string) {
	fs := flag.NewFlagSet("rollback", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	_ = fs.Parse(args)

	upd := loadUpdaterOnly(*cfgPath, *dataDir)
	if err := upd.Rollback(context.Background()); err != nil {
		log.Fatalf("rollback failed: %v", err)
	}
	fmt.Println("Rollback completed.")
}

func loadUpdaterOnly(cfgPath, dataDir string) *updater.Manager {
	cfg, err := config.Load(cfgPath, dataDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	upd := updater.New(Version, cfg.Update, cfg.DataDir)
	upd.SetMaxBackups(cfg.MaxBackups)
	return upd
}

// cmdInternalUpdateOp performs DataDir operations on behalf of the root updater, re-executed with the
// DataDir owner's uid/gid so root never touches files an unprivileged process could have tampered with.
func cmdInternalUpdateOp(args []string) {
	fs := flag.NewFlagSet("internal-update-op", flag.ExitOnError)
	dataDir := fs.String("data", "/data/finance", "data directory")
	maxBackups := fs.Int("max-backups", 10, "rolling backups to keep")
	_ = fs.Parse(args)
	if os.Geteuid() == 0 {
		log.Fatal("internal-update-op must not run as root")
	}
	upd := updater.New(Version, config.UpdateConfig{}, *dataDir)
	upd.SetMaxBackups(*maxBackups)
	var err error
	switch fs.Arg(0) {
	case "status":
		err = upd.WriteOpStateLocal(fs.Arg(1), fs.Arg(2))
	case "take-request":
		var v string
		if v, err = upd.TakeRequestLocal(); err == nil {
			fmt.Println(v)
		}
	case "backup":
		err = upd.BackupLocal(fs.Arg(1))
	default:
		err = fmt.Errorf("unknown op %q", fs.Arg(0))
	}
	if err != nil {
		log.Fatalf("internal-update-op %s: %v", fs.Arg(0), err)
	}
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func cmdDemo(args []string) {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	dataDir := fs.String("data", "/tmp/spendbox-demo", "demo data directory")
	listen := fs.String("listen", "127.0.0.1:8766", "listen address")
	_ = fs.Parse(args)

	_ = os.RemoveAll(*dataDir)
	cfg := config.DefaultConfig(*dataDir)
	cfg.ListenAddr = *listen
	cfg.StableWaitSec = 0
	cfg.ScanIntervalSec = 10

	st, err := store.Open(cfg.DataDir, cfg.MaxBackups)
	if err != nil {
		log.Fatalf("demo store: %v", err)
	}
	demoAccounts := []model.Account{
		{
			Slug: "horizon-checking", Name: "Horizon Checking", Institution: "Horizon Bank",
			Type: model.AccountChecking, Last4: "4401", ParserProfile: "standard_checking",
			MatchKeywords: []string{"Horizon Bank", "Checking Statement"},
		},
		{
			Slug: "summit-card", Name: "Summit Rewards Visa", Institution: "Summit Card",
			Type: model.AccountCreditCard, Last4: "8821", ParserProfile: "standard_cc",
			MatchKeywords: []string{"Summit Card", "Credit Card Statement"},
		},
	}
	if err := st.SaveAccounts(demoAccounts); err != nil {
		log.Fatalf("save demo accounts: %v", err)
	}
	for _, r := range []model.Rule{
		{ID: "demo-tj", Pattern: "TRADER JOE", CategoryID: "groceries", Source: "user"},
		{ID: "demo-wholefoods", Pattern: "WHOLE FOODS", CategoryID: "groceries", Source: "user"},
		{ID: "demo-rent", Pattern: "OAKWOOD APARTMENTS", CategoryID: "housing", Source: "user"},
		{ID: "demo-internet", Pattern: "FIBERNET", CategoryID: "utilities", Source: "user"},
		{ID: "demo-spotify", Pattern: "SPOTIFY", CategoryID: "subscriptions", Source: "user"},
		{ID: "demo-shell", Pattern: "SHELL OIL", CategoryID: "transport", Source: "user"},
	} {
		_ = st.AddRule(r)
	}

	reg, err := pdf.NewRegistry(nil)
	if err != nil {
		log.Fatalf("registry: %v", err)
	}
	ing, err := ingest.New(cfg, st, reg)
	if err != nil {
		log.Fatalf("ingester: %v", err)
	}

	inbox := filepath.Join(cfg.SyncDir, "Inbox")
	seedDemoPDFs(inbox)

	sum := ing.ScanOnce(context.Background())
	log.Printf("demo seed scan: scanned=%d ingested=%d needs_review=%d", sum.Scanned, sum.Ingested, sum.NeedsReview)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	upd := updater.New(Version, cfg.Update, cfg.DataDir)
	srv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: web.New(Version, st, categorizer.New(), ing, upd),
	}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()
	log.Printf("SpendBox DEMO running at http://%s (data=%s)", cfg.ListenAddr, cfg.DataDir)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("demo server: %v", err)
	}
}

func seedDemoPDFs(inbox string) {
	// 3 months of Checking + Credit Card PDFs across Q3 & Q4 2026 + 1 intentionally broken checksum PDF
	files := map[string][]string{
		"raw_checking_2026_09.pdf": {
			"Horizon Bank - Monthly Checking Statement",
			"Account Number: XXXX-4401",
			"Statement Closing Date: 2026-09-30",
			"Beginning Balance: $12,000.00",
			"Total Deposits: $6,200.00",
			"Total Withdrawals: $3,280.00",
			"Ending Balance: $14,920.00",
			"",
			"2026-09-01   ACME CORP DIRECT DEPOSIT             +3,100.00",
			"2026-09-03   OAKWOOD APARTMENTS RENT              -2,200.00",
			"2026-09-12   FIBERNET INTERNET                       -80.00",
			"2026-09-15   ACME CORP DIRECT DEPOSIT             +3,100.00",
			"2026-09-25   SUMMIT CARD AUTOPAY                  -1,000.00",
		},
		"raw_cc_2026_09.pdf": {
			"Summit Card - Monthly Credit Card Statement",
			"Account Ending In: 8821",
			"Statement Closing Date: 2026-09-28",
			"Previous Balance: $1,000.00",
			"Payments & Credits: $1,045.00",
			"Total Purchases: $694.40",
			"New Balance: $649.40",
			"",
			"2026-09-04   TRADER JOE'S #114                      142.80",
			"2026-09-08   SQ *BLUE BOTTLE COFFEE                  14.50",
			"2026-09-14   WHOLE FOODS MARKET                     188.10",
			"2026-09-18   TARGET 0002491                         195.00",
			"2026-09-20   TARGET 0002491 RETURN                  -45.00",
			"2026-09-22   SHELL OIL 57442                         54.00",
			"2026-09-24   TST* RAMEN NAYA                         84.00",
			"2026-09-26   SPOTIFY USA                             16.00",
			"2026-09-26   PAYMENT THANK YOU                   -1,000.00",
		},
		"raw_checking_2026_10.pdf": {
			"Horizon Bank - Monthly Checking Statement",
			"Account Number: XXXX-4401",
			"Statement Closing Date: 2026-10-31",
			"Beginning Balance: $14,920.00",
			"Total Deposits: $6,200.00",
			"Total Withdrawals: $2,929.40",
			"Ending Balance: $18,190.60",
			"",
			"2026-10-01   ACME CORP DIRECT DEPOSIT             +3,100.00",
			"2026-10-03   OAKWOOD APARTMENTS RENT              -2,200.00",
			"2026-10-12   FIBERNET INTERNET                       -80.00",
			"2026-10-15   ACME CORP DIRECT DEPOSIT             +3,100.00",
			"2026-10-25   SUMMIT CARD AUTOPAY                    -649.40",
		},
		"raw_cc_2026_10.pdf": {
			"Summit Card - Monthly Credit Card Statement",
			"Account Ending In: 8821",
			"Statement Closing Date: 2026-10-28",
			"Previous Balance: $649.40",
			"Payments & Credits: $649.40",
			"Total Purchases: $912.75",
			"New Balance: $912.75",
			"",
			"2026-10-02   TRADER JOE'S #114                      165.25",
			"2026-10-09   DELTA AIR LINES                        412.00",
			"2026-10-15   WHOLE FOODS MARKET                     194.50",
			"2026-10-19   AMZN MKTP US*9A2B1                      76.00",
			"2026-10-23   SHELL OIL 57442                         49.00",
			"2026-10-26   SPOTIFY USA                             16.00",
			"2026-10-26   PAYMENT THANK YOU                     -649.40",
		},
		"raw_checking_2026_11.pdf": {
			"Horizon Bank - Monthly Checking Statement",
			"Account Number: XXXX-4401",
			"Statement Closing Date: 2026-11-30",
			"Beginning Balance: $18,190.60",
			"Total Deposits: $6,218.50",
			"Total Withdrawals: $3,192.75",
			"Ending Balance: $21,216.35",
			"",
			"2026-11-01   ACME CORP DIRECT DEPOSIT             +3,100.00",
			"2026-11-03   OAKWOOD APARTMENTS RENT              -2,200.00",
			"2026-11-12   FIBERNET INTERNET                       -80.00",
			"2026-11-15   ACME CORP DIRECT DEPOSIT             +3,100.00",
			"2026-11-25   SUMMIT CARD AUTOPAY                    -912.75",
			"2026-11-30   INTEREST PAID                           +18.50",
		},
		"raw_cc_2026_11.pdf": {
			"Summit Card - Monthly Credit Card Statement",
			"Account Ending In: 8821",
			"Statement Closing Date: 2026-11-28",
			"Previous Balance: $912.75",
			"Payments & Credits: $912.75",
			"Total Purchases: $638.90",
			"New Balance: $638.90",
			"",
			"2026-11-05   TRADER JOE'S #114                      178.40",
			"2026-11-11   TST* HAKATA SUSHI                      118.50",
			"2026-11-16   WHOLE FOODS MARKET                     210.00",
			"2026-11-21   COSTCO WHSE #0412                      116.00",
			"2026-11-26   SPOTIFY USA                             16.00",
			"2026-11-26   PAYMENT THANK YOU                     -912.75",
		},
		// Intentionally mismatched PDF to demonstrate NeedsReview checksum gate
		"broken_checksum_sample.pdf": {
			"Summit Card - Monthly Credit Card Statement",
			"Account Ending In: 8821",
			"Statement Closing Date: 2026-12-05",
			"Previous Balance: $638.90",
			"Payments & Credits: $0.00",
			"Total Purchases: $250.00",
			"New Balance: $888.90",
			"",
			"2026-12-01   TRADER JOE'S #114                      187.50",
		},
	}
	for name, lines := range files {
		if err := pdf.WriteSyntheticPDF(filepath.Join(inbox, name), lines); err != nil {
			log.Fatalf("seed %s: %v", name, err)
		}
	}
}
