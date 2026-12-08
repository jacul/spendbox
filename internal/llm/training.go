package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"spendbox/internal/categorizer"
	"spendbox/internal/model"
	"spendbox/internal/pdf"
	"spendbox/internal/store"
)

// TrainingExportOptions controls JSONL fine-tuning dataset generation from verified SpendBox data.
type TrainingExportOptions struct {
	OutDir        string
	PDFToTextBin  string
	HoldoutMonths int // Number of newest distinct statement months reserved for valid.jsonl + holdout-pdfs.txt
}

// TrainingExportSummary reports counts produced by ExportTrainingData.
type TrainingExportSummary struct {
	StatementsUsed    int      `json:"statements_used"`
	StatementsSkipped int      `json:"statements_skipped"`
	TrainExamples     int      `json:"train_examples"`
	ValidExamples     int      `json:"valid_examples"`
	HoldoutPDFs       []string `json:"holdout_pdfs"`
}

type chatExample struct {
	Messages []chatMessage `json:"messages"`
}

// ExportTrainingData generates MLX-LM / OpenAI chat JSONL files (train.jsonl, valid.jsonl)
// and holdout-pdfs.txt strictly from penny-reconciled statements and human-verified categories.
func ExportTrainingData(ctx context.Context, st *store.Store, opts TrainingExportOptions) (*TrainingExportSummary, error) {
	if opts.OutDir == "" {
		return nil, fmt.Errorf("out dir is required")
	}
	if opts.HoldoutMonths <= 0 {
		opts.HoldoutMonths = 2
	}
	if err := os.MkdirAll(opts.OutDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir out dir: %w", err)
	}

	ext := pdf.NewExtractor(opts.PDFToTextBin)
	acctMap := make(map[string]model.Account)
	for _, a := range st.Accounts() {
		acctMap[a.Slug] = a
	}

	// Collect all penny-verified statements whose raw PDF is still present under dataDir/raw/.
	type stmtWithPDF struct {
		stmt    *model.Statement
		pdfPath string
		acct    model.Account
	}
	var verified []stmtWithPDF
	monthSet := make(map[string]bool)
	summary := &TrainingExportSummary{}

	for _, sm := range st.Statements() {
		if !sm.Reconciliation.Passed || len(sm.Transactions) == 0 {
			summary.StatementsSkipped++
			continue
		}
		rawPath := filepath.Join(st.DataDir(), "raw", sm.SourceSHA256+".pdf")
		if _, err := os.Stat(rawPath); err != nil {
			// Fallback to archived path if raw snapshot missing.
			if sm.ArchivedPath != "" {
				if _, err2 := os.Stat(sm.ArchivedPath); err2 == nil {
					rawPath = sm.ArchivedPath
				} else {
					summary.StatementsSkipped++
					continue
				}
			} else {
				summary.StatementsSkipped++
				continue
			}
		}
		acct, ok := acctMap[sm.AccountSlug]
		if !ok {
			acct = model.Account{Slug: sm.AccountSlug, Name: sm.AccountSlug, Type: model.AccountChecking}
		}
		verified = append(verified, stmtWithPDF{stmt: sm, pdfPath: rawPath, acct: acct})
		monthSet[sm.StatementMonth] = true
	}

	// Chronological holdout split: newest HoldoutMonths go to valid.jsonl + holdout-pdfs.txt.
	months := make([]string, 0, len(monthSet))
	for m := range monthSet {
		months = append(months, m)
	}
	sort.Strings(months)

	holdoutSet := make(map[string]bool)
	if len(months) > 1 {
		nHold := opts.HoldoutMonths
		if nHold >= len(months) {
			nHold = 1
		}
		for _, m := range months[len(months)-nHold:] {
			holdoutSet[m] = true
		}
	}

	var trainEx, validEx []chatExample
	trainEmptySeen := 0

	for _, item := range verified {
		layoutText, err := ext.ExtractLayout(ctx, item.pdfPath)
		if err != nil {
			summary.StatementsSkipped++
			continue
		}
		pages := splitPages(layoutText)
		if len(pages) == 0 {
			summary.StatementsSkipped++
			continue
		}
		summary.StatementsUsed++
		isHoldout := holdoutSet[item.stmt.StatementMonth]
		if isHoldout {
			summary.HoldoutPDFs = append(summary.HoldoutPDFs, item.pdfPath)
		}

		// 1. Metadata example
		summaryText := pages[0]
		if len(pages) > 1 && len(summaryText) < 4500 {
			summaryText = pages[0] + "\n\n--- PAGE 2 ---\n\n" + pages[1]
		}
		metaAns := metaPayload{
			Institution:      item.acct.Institution,
			AccountName:      item.acct.Name,
			AccountType:      string(item.acct.Type),
			Last4:            item.acct.Last4,
			ClosingDate:      item.stmt.ClosingDate,
			BeginningBalance: centsPtrToDollars(item.stmt.Totals.BeginningBalanceCents),
			EndingBalance:    centsPtrToDollars(item.stmt.Totals.EndingBalanceCents),
			TotalDebits:      centsPtrToDollars(item.stmt.Totals.TotalDebitsCents),
			TotalCredits:     centsPtrToDollars(item.stmt.Totals.TotalCreditsCents),
		}
		metaBytes, _ := json.Marshal(metaAns)
		metaEx := chatExample{
			Messages: []chatMessage{
				{Role: "system", Content: MetadataSystemPrompt},
				{Role: "user", Content: buildMetadataUserPrompt(item.acct, summaryText)},
				{Role: "assistant", Content: string(metaBytes)},
			},
		}
		if isHoldout {
			validEx = append(validEx, metaEx)
		} else {
			trainEx = append(trainEx, metaEx)
		}

		// 2. Page-level transaction examples (line-verified assignment; cap empty pages to avoid [] bias).
		pageBuckets, matchedCount := AssignTransactionsToPages(pages, item.stmt.Transactions)
		if matchedCount < len(item.stmt.Transactions) {
			// Skip page-tx export for this statement if any row could not be placed confidently.
			continue
		}
		emptyEmitted := 0
		for idx, pageText := range pages {
			if !hasMoneyRe.MatchString(pageText) {
				continue
			}
			txList := pageBuckets[idx]
			if len(txList) == 0 {
				// Keep at most 1 empty-page example per 3 training statements (~15% negative balance)
				// so 4-token `{"transactions":[]}` examples don't overpower 300-token active pages.
				if !isHoldout {
					if emptyEmitted >= 1 {
						continue
					}
					trainEmptySeen++
					if trainEmptySeen%3 != 1 {
						continue
					}
				}
				emptyEmitted++
				txList = []txItem{}
			}
			ans := pageTxPayload{Transactions: txList}
			ansBytes, _ := json.Marshal(ans)
			ex := chatExample{
				Messages: []chatMessage{
					{Role: "system", Content: PageTxSystemPrompt},
					{Role: "user", Content: buildPageTxUserPrompt(item.acct, item.stmt.ClosingDate, idx+1, len(pages), pageText)},
					{Role: "assistant", Content: string(ansBytes)},
				},
			}
			if isHoldout {
				validEx = append(validEx, ex)
			} else {
				trainEx = append(trainEx, ex)
			}
		}
	}

	// 3. Human-verified merchant categorization examples (user/default rules + explicit overrides).
	catEx := buildCategorizationExamples(st)
	for i, ex := range catEx {
		if len(catEx) >= 4 && i%5 == 4 {
			validEx = append(validEx, ex)
		} else {
			trainEx = append(trainEx, ex)
		}
	}

	if err := writeJSONL(filepath.Join(opts.OutDir, "train.jsonl"), trainEx); err != nil {
		return nil, err
	}
	if err := writeJSONL(filepath.Join(opts.OutDir, "valid.jsonl"), validEx); err != nil {
		return nil, err
	}
	sort.Strings(summary.HoldoutPDFs)
	holdoutBody := strings.Join(summary.HoldoutPDFs, "\n")
	if holdoutBody != "" {
		holdoutBody += "\n"
	}
	if err := os.WriteFile(filepath.Join(opts.OutDir, "holdout-pdfs.txt"), []byte(holdoutBody), 0o600); err != nil {
		return nil, err
	}

	summary.TrainExamples = len(trainEx)
	summary.ValidExamples = len(validEx)
	return summary, nil
}

var summarySkipLineRe = regexp.MustCompile(`(?i)^\s*(?:beginning|ending|previous|new|opening|closing)\s+balance\b|^\s*(?:total|subtotal)\s+(?:purchases|payments|credits|debits|deposits|withdrawals|checks|fees|interest|new\s+charges|other\s+credits)\b|^\s*(?:credit\s+limit|available\s+credit|minimum\s+payment)\b`)

// AssignTransactionsToPages maps each verified transaction onto the exact PDF page containing
// a non-summary line with BOTH the exact word-bounded dollar amount AND a matching date or
// merchant/check token. This prevents Page 1 summary totals from stealing transactions from Pages 2+.
func AssignTransactionsToPages(pages []string, txs []model.Transaction) ([][]txItem, int) {
	buckets := make([][]txItem, len(pages))
	pageLines := make([][]string, len(pages))
	for i, p := range pages {
		pageLines[i] = strings.Split(p, "\n")
	}
	// Track consumed (page, line) pairs so duplicate identical-amount rows map to distinct lines.
	usedLine := make(map[[2]int]bool)
	matchedCount := 0

	for _, tx := range txs {
		absCents := tx.AmountCents
		dir := "credit"
		if absCents < 0 {
			absCents = -absCents
			dir = "debit"
		}
		dollars := math.Round(float64(absCents)) / 100.0
		amtPlain := fmt.Sprintf("%.2f", dollars)
		amtComma := strings.TrimPrefix(pdf.FormatCents(absCents), "$")

		amtPat := `(?:^|[^0-9,])(?:` + regexp.QuoteMeta(amtComma)
		if amtPlain != amtComma {
			amtPat += `|` + regexp.QuoteMeta(amtPlain)
		}
		amtPat += `)(?:[^0-9]|$)`
		amtRe := regexp.MustCompile(amtPat)

		dateTokens := buildDateTokens(tx.Date)
		descTokens := buildDescTokens(tx.Description)

		bestPage, bestLine, bestScore := -1, -1, 0
		for pIdx, lines := range pageLines {
			for lIdx, line := range lines {
				if usedLine[[2]int{pIdx, lIdx}] || summarySkipLineRe.MatchString(line) {
					continue
				}
				if !amtRe.MatchString(line) {
					continue
				}
				// Check both the current line and immediate adjacent line (for wrapped descriptions).
				window := line
				if lIdx > 0 {
					window = lines[lIdx-1] + " " + window
				}
				if lIdx+1 < len(lines) {
					window = window + " " + lines[lIdx+1]
				}
				windowUpper := strings.ToUpper(window)

				score := 0
				hasDate := false
				for _, dt := range dateTokens {
					if strings.Contains(windowUpper, dt) {
						hasDate = true
						score += 4
						break
					}
				}
				descHits := 0
				for _, w := range descTokens {
					if strings.Contains(windowUpper, w) {
						descHits++
					}
				}
				score += descHits * 2

				// Require at least date OR merchant/check match on the line window (never bare amount alone).
				if !hasDate && descHits == 0 {
					continue
				}
				// Prefer later pages slightly on exact score ties so summary boxes on page 1 never win ties.
				if score > bestScore || (score == bestScore && bestPage == 0 && pIdx > 0) {
					bestScore = score
					bestPage = pIdx
					bestLine = lIdx
				}
			}
		}

		if bestPage >= 0 {
			usedLine[[2]int{bestPage, bestLine}] = true
			matchedCount++
			buckets[bestPage] = append(buckets[bestPage], txItem{
				Date:        tx.Date,
				Description: tx.Description,
				Amount:      dollars,
				Direction:   dir,
			})
		}
	}
	return buckets, matchedCount
}

func buildDateTokens(isoDate string) []string {
	t, err := time.Parse("2006-01-02", isoDate)
	if err != nil {
		return nil
	}
	return []string{
		strings.ToUpper(t.Format("01/02/2006")),
		strings.ToUpper(t.Format("01/02/06")),
		strings.ToUpper(t.Format("01/02")),
		strings.ToUpper(t.Format("1/2/06")),
		strings.ToUpper(t.Format("1/2")),
		strings.ToUpper(t.Format("Jan 02")),
		strings.ToUpper(t.Format("Jan 2")),
		strings.ToUpper(t.Format("2006-01-02")),
	}
}

func buildDescTokens(desc string) []string {
	// Extract check numbers or distinctive 4+ char words from merchant description.
	re := regexp.MustCompile(`[A-Za-z0-9]{3,}`)
	raw := re.FindAllString(strings.ToUpper(desc), -1)
	stop := map[string]bool{"THE": true, "AND": true, "FOR": true, "INC": true, "LLC": true, "CHECK": true, "PAYMENT": true, "PURCHASE": true, "CARD": true}
	var out []string
	for _, w := range raw {
		if stop[w] {
			continue
		}
		if len(w) >= 4 || (len(w) == 3 && w[0] >= '0' && w[0] <= '9') {
			out = append(out, w)
			if len(out) >= 4 {
				break
			}
		}
	}
	return out
}

func buildCategorizationExamples(st *store.Store) []chatExample {
	categories := st.Categories()
	if len(categories) == 0 {
		return nil
	}
	// Only use human-authored/default rules and explicit overrides (never feedback-loop llm rules).
	var humanRules []model.Rule
	for _, r := range st.Rules() {
		if r.Source != "llm" {
			humanRules = append(humanRules, r)
		}
	}
	acctTypeBySlug := make(map[string]model.AccountType)
	for _, a := range st.Accounts() {
		acctTypeBySlug[a.Slug] = a.Type
	}
	overrides := st.Overrides()
	projected := categorizer.New().Apply(st.AllRawTransactions(), humanRules, overrides)

	type mInfo struct {
		catID    string
		acctType model.AccountType
		negCnt   int
		posCnt   int
		sample   string
	}
	merchantCat := make(map[string]*mInfo)
	for _, tx := range projected {
		if tx.MerchantKey == "" || tx.CategoryID == "" || model.IsCheckMerchant(tx.MerchantKey) {
			continue
		}
		if tx.CategorySource == "override" || tx.CategorySource == "rule" {
			info, ok := merchantCat[tx.MerchantKey]
			if !ok {
				sample := tx.Description
				if len([]rune(sample)) > 80 {
					sample = string([]rune(sample)[:80])
				}
				info = &mInfo{
					catID:    tx.CategoryID,
					acctType: acctTypeBySlug[tx.AccountSlug],
					sample:   sample,
				}
				merchantCat[tx.MerchantKey] = info
			}
			if tx.AmountCents < 0 {
				info.negCnt++
			} else if tx.AmountCents > 0 {
				info.posCnt++
			}
		}
	}
	// Also include explicit non-regex user rules directly in case no historical tx matched yet.
	for _, r := range humanRules {
		if r.Pattern != "" && !strings.HasPrefix(r.Pattern, "re:") {
			key := strings.ToUpper(strings.TrimSpace(r.Pattern))
			if model.IsCheckMerchant(key) {
				continue
			}
			if _, exists := merchantCat[key]; !exists {
				merchantCat[key] = &mInfo{catID: r.CategoryID}
			}
		}
	}

	keys := make([]string, 0, len(merchantCat))
	for k := range merchantCat {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return nil
	}

	const batchSize = 15
	var examples []chatExample
	for start := 0; start < len(keys); start += batchSize {
		end := start + batchSize
		if end > len(keys) {
			end = len(keys)
		}
		chunkKeys := keys[start:end]
		chunkInputs := make([]categorizer.MerchantInput, 0, len(chunkKeys))
		sugs := make([]categorizer.Suggestion, 0, len(chunkKeys))
		for _, k := range chunkKeys {
			info := merchantCat[k]
			dir := ""
			if info.posCnt > 0 && info.negCnt == 0 {
				dir = "inflow"
			} else if info.negCnt > 0 && info.posCnt == 0 {
				dir = "outflow"
			} else if info.posCnt > 0 && info.negCnt > 0 {
				dir = "mixed"
			}
			chunkInputs = append(chunkInputs, categorizer.MerchantInput{
				MerchantKey:       k,
				AccountType:       info.acctType,
				Direction:         dir,
				TxCount:           info.negCnt + info.posCnt,
				SampleDescription: info.sample,
			})
			sugs = append(sugs, categorizer.Suggestion{
				MerchantKey: k,
				CategoryID:  info.catID,
				Confidence:  0.98,
			})
		}
		ansBytes, _ := json.Marshal(classifyResponse{Suggestions: sugs})
		examples = append(examples, chatExample{
			Messages: []chatMessage{
				{Role: "system", Content: ClassifySystemPrompt},
				{Role: "user", Content: buildClassifyUserPrompt(categories, chunkInputs)},
				{Role: "assistant", Content: string(ansBytes)},
			},
		})
	}
	return examples
}

func centsPtrToDollars(p *int64) *float64 {
	if p == nil {
		return nil
	}
	v := math.Round(float64(*p)) / 100.0
	return &v
}

func writeJSONL(path string, rows []chatExample) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		if _, err := bw.Write(raw); err != nil {
			return err
		}
		if err := bw.WriteByte('\n'); err != nil {
			return err
		}
	}
	return bw.Flush()
}
