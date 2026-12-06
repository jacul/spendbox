package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"spendbox/internal/auth"
	"spendbox/internal/categorizer"
	"spendbox/internal/config"
	"spendbox/internal/ingest"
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
	case "dry-run":
		cmdDryRun(args)
	case "redact":
		cmdRedact(args)
	case "update":
		cmdUpdate(args)
	case "apply-update":
		cmdApplyUpdate(args)
	case "rollback":
		cmdRollback(args)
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
  spendbox dry-run      [-config path] [-data dir] <file.pdf>       Test parsing & reconciliation without modifying state
  spendbox redact       [-pdftotext bin] <file.pdf>                 Output privacy-scrubbed layout text for parser development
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
	reg, err := pdf.NewRegistry(cfg.ParserProfiles)
	if err != nil {
		log.Fatalf("init parser registry: %v", err)
	}
	ing, err := ingest.New(cfg, st, reg)
	if err != nil {
		log.Fatalf("init ingester: %v", err)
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

	// Initial scan on startup
	sum := ing.ScanOnce(ctx)
	log.Printf("initial scan: scanned=%d ingested=%d needs_review=%d skipped=%d", sum.Scanned, sum.Ingested, sum.NeedsReview, sum.Skipped)

	// Background Inbox scanner
	if cfg.ScanIntervalSec > 0 {
		go func() {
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
	}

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
	if webOpts.PasswordHash == "" {
		log.Printf("WARNING: SPENDBOX_AUTH_HASH is not set; Web UI authentication is disabled")
	}
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           web.New(Version, st, categorizer.New(), ing, upd, webOpts),
		ReadHeaderTimeout: 10 * time.Second,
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

func cmdDryRun(args []string) {
	fs := flag.NewFlagSet("dry-run", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		log.Fatal("usage: spendbox dry-run [-config path] [-data dir] <file.pdf>")
	}
	_, _, _, ing, _ := loadRuntime(*cfgPath, *dataDir)
	parsed, err := ing.DryRun(context.Background(), fs.Arg(0))
	if err != nil {
		log.Fatalf("dry-run failed: %v", err)
	}
	fmt.Printf("Account:        %s (%s)\n", parsed.Account.Name, parsed.Account.Slug)
	fmt.Printf("Statement:      %s (closed %s)\n", parsed.StatementMonth, parsed.ClosingDate)
	fmt.Printf("Transactions:   %d\n", len(parsed.Transactions))
	fmt.Printf("Parsed Debits:  %s\n", pdf.FormatCents(parsed.Reconciliation.ParsedDebitsCents))
	fmt.Printf("Parsed Credits: %s\n", pdf.FormatCents(parsed.Reconciliation.ParsedCreditsCents))
	fmt.Printf("Reconciliation: passed=%v (%s)\n", parsed.Reconciliation.Passed, parsed.Reconciliation.Message)
	if !parsed.Reconciliation.Passed {
		os.Exit(1)
	}
}

func cmdRedact(args []string) {
	fs := flag.NewFlagSet("redact", flag.ExitOnError)
	pdfBin := fs.String("pdftotext", "pdftotext", "path to pdftotext binary")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		log.Fatal("usage: spendbox redact <file.pdf>")
	}
	ext := pdf.NewExtractor(*pdfBin)
	layout, err := ext.ExtractLayout(context.Background(), fs.Arg(0))
	if err != nil {
		log.Fatalf("extract failed: %v", err)
	}
	fmt.Print(pdf.RedactLayout(layout))
}

func cmdUpdate(args []string) {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	ver := fs.String("version", "", "target release tag (default: latest)")
	force := fs.Bool("force", false, "allow re-installing or downgrading to an older version")
	_ = fs.Parse(args)

	_, st, _, _, upd := loadRuntime(*cfgPath, *dataDir)
	if err := upd.ApplyUpdate(context.Background(), st, *ver, *force); err != nil {
		log.Fatalf("update failed: %v", err)
	}
	fmt.Println("Update succeeded.")
}

func cmdHashPassword(args []string) {
	var pw string
	if len(args) > 0 {
		pw = args[0]
	} else {
		fmt.Fprint(os.Stderr, "Enter password (min 8 chars): ")
		if _, err := fmt.Scanln(&pw); err != nil {
			log.Fatalf("read password: %v", err)
		}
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

	_, st, _, _, upd := loadRuntime(*cfgPath, *dataDir)
	if err := upd.ApplyQueuedRequest(context.Background(), st); err != nil {
		log.Fatalf("apply-update failed: %v", err)
	}
	fmt.Println("Queued update applied successfully.")
}

func cmdRollback(args []string) {
	fs := flag.NewFlagSet("rollback", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/spendbox/config.yaml", "path to config.yaml")
	dataDir := fs.String("data", "/data/finance", "data directory")
	_ = fs.Parse(args)

	_, _, _, _, upd := loadRuntime(*cfgPath, *dataDir)
	if err := upd.Rollback(context.Background()); err != nil {
		log.Fatalf("rollback failed: %v", err)
	}
	fmt.Println("Rollback completed.")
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
