package categorizer

import (
	"context"
	"math"
	"regexp"
	"strings"
	"time"

	"spendbox/internal/model"
)

// Suggestion represents a v2 local-LLM classification proposal for an unseen merchant.
type Suggestion struct {
	MerchantKey string  `json:"merchant_key"`
	CategoryID  string  `json:"category_id"`
	Confidence  float64 `json:"confidence"`
	CleanName   string  `json:"clean_name,omitempty"`
}

// LocalLLMClassifier is the clean v2 extension hook for plugging in a local LLM
// (e.g. Ollama / llama.cpp / mlx-lm) without changing the core categorization pipeline.
type LocalLLMClassifier interface {
	ClassifyBatch(ctx context.Context, merchants []string, categories []model.Category) ([]Suggestion, error)
}

// Engine projects deterministic rules, transfer matching, and human overrides onto raw transactions.
type Engine struct {
	LLM LocalLLMClassifier // Optional v2 hook; nil in v1
}

// New creates a categorization engine.
func New() *Engine {
	return &Engine{}
}

// Apply evaluates transactions in priority order:
//  1. Explicit per-transaction human overrides (overrides.json)
//  2. Deterministic merchant rules (rules.yaml)
//  3. Automatic inter-account transfer pairing (opposite amounts across different accounts within ±5 days)
func (e *Engine) Apply(raw []model.Transaction, rules []model.Rule, overrides map[string]model.Override) []model.Transaction {
	txs := make([]model.Transaction, len(raw))
	copy(txs, raw)

	compiled := compileRules(rules)

	// Pass 1 & 2: overrides and deterministic rules.
	for i := range txs {
		tx := &txs[i]
		if ov, ok := overrides[tx.ID]; ok {
			tx.CategoryID = ov.CategoryID
			tx.CategorySource = "override"
			tx.Note = ov.Note
			continue
		}
		if ruleID, catID, ok := matchRule(*tx, compiled); ok {
			tx.CategoryID = catID
			tx.CategorySource = "rule"
			tx.MatchedRuleID = ruleID
		}
	}

	// Pass 3: pair opposite-amount transfers across distinct accounts within ±5 days.
	pairTransfers(txs)
	return txs
}

type compiledRule struct {
	rule  model.Rule
	re    *regexp.Regexp
	upper string
}

func compileRules(rules []model.Rule) []compiledRule {
	out := make([]compiledRule, 0, len(rules))
	for _, r := range rules {
		cr := compiledRule{rule: r}
		if strings.HasPrefix(r.Pattern, "re:") {
			if re, err := regexp.Compile("(?i)" + strings.TrimPrefix(r.Pattern, "re:")); err == nil {
				cr.re = re
			}
		} else {
			cr.upper = strings.ToUpper(strings.TrimSpace(r.Pattern))
		}
		out = append(out, cr)
	}
	return out
}

func matchRule(tx model.Transaction, rules []compiledRule) (string, string, bool) {
	descUpper := strings.ToUpper(tx.Description)
	keyUpper := strings.ToUpper(tx.MerchantKey)
	for _, cr := range rules {
		if cr.rule.Account != "" && cr.rule.Account != tx.AccountSlug {
			continue
		}
		if cr.re != nil {
			if cr.re.MatchString(tx.Description) || cr.re.MatchString(tx.MerchantKey) {
				return cr.rule.ID, cr.rule.CategoryID, true
			}
		} else if cr.upper != "" {
			if strings.Contains(descUpper, cr.upper) || strings.Contains(keyUpper, cr.upper) {
				return cr.rule.ID, cr.rule.CategoryID, true
			}
		}
	}
	return "", "", false
}

func pairTransfers(txs []model.Transaction) {
	const maxDayGap = 5
	dates := make([]time.Time, len(txs))
	validDate := make([]bool, len(txs))
	for i, tx := range txs {
		if t, err := time.Parse("2006-01-02", tx.Date); err == nil {
			dates[i] = t
			validDate[i] = true
		}
	}

	paired := make([]bool, len(txs))
	for i := 0; i < len(txs); i++ {
		if paired[i] || !validDate[i] || txs[i].AmountCents == 0 {
			continue
		}
		// Never override an explicit human override that placed a tx into a non-transfer category.
		if txs[i].CategorySource == "override" && txs[i].CategoryID != "transfer" {
			continue
		}
		bestJ := -1
		bestDays := maxDayGap + 1
		for j := i + 1; j < len(txs); j++ {
			if paired[j] || !validDate[j] {
				continue
			}
			if txs[i].AccountSlug == txs[j].AccountSlug {
				continue
			}
			if txs[i].AmountCents != -txs[j].AmountCents {
				continue
			}
			if txs[j].CategorySource == "override" && txs[j].CategoryID != "transfer" {
				continue
			}
			gap := int(math.Abs(dates[i].Sub(dates[j]).Hours() / 24))
			if gap > maxDayGap {
				continue
			}
			// Require at least one side to already look like a transfer/payment OR uncategorized.
			if !(looksLikeTransfer(txs[i]) || looksLikeTransfer(txs[j])) {
				continue
			}
			if gap < bestDays {
				bestDays = gap
				bestJ = j
			}
		}
		if bestJ != -1 {
			paired[i] = true
			paired[bestJ] = true
			txs[i].TransferPairID = txs[bestJ].ID
			txs[bestJ].TransferPairID = txs[i].ID
			if txs[i].CategorySource != "override" {
				txs[i].CategoryID = "transfer"
				txs[i].CategorySource = "transfer"
			}
			if txs[bestJ].CategorySource != "override" {
				txs[bestJ].CategoryID = "transfer"
				txs[bestJ].CategorySource = "transfer"
			}
		}
	}
}

func looksLikeTransfer(tx model.Transaction) bool {
	if tx.CategoryID == "transfer" {
		return true
	}
	u := strings.ToUpper(tx.Description)
	for _, kw := range []string{"PAYMENT", "AUTOPAY", "TRANSFER", "XFER", "CARD", "SAVINGS", "CHECKING"} {
		if strings.Contains(u, kw) {
			return true
		}
	}
	return false
}
