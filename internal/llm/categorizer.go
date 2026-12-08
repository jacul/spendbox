package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"spendbox/internal/categorizer"
	"spendbox/internal/model"
)

// Classifier implements categorizer.LocalLLMClassifier using the shared local LLM client.
type Classifier struct {
	client *Client
}

// NewClassifier creates a local-LLM merchant categorizer.
func NewClassifier(client *Client) *Classifier {
	return &Classifier{client: client}
}

type classifyResponse struct {
	Suggestions []categorizer.Suggestion `json:"suggestions"`
}

// ClassifySystemPrompt is shared between runtime merchant classification and training-data export.
const ClassifySystemPrompt = `You classify bank statement merchant groups into personal finance category IDs.
Each input item includes merchant_key, account_type ("checking", "savings", "credit_card"), direction ("outflow" = withdrawal/purchase, "inflow" = deposit/credit/refund, "mixed"), tx_count, and sample_description.
Return ONLY valid JSON matching the schema.
Rules:
- Use ONLY category_id values from the provided list, respecting each category's kind ("expense", "income", "transfer").
- Give HIGH confidence (0.80–0.98) whenever the merchant, retailer, or institution is recognizable, including:
  * Online & big-box retail: Amazon/AMZN, Target, Walmart -> shopping; Costco, supermarkets -> groceries (Amazon Prime -> subscriptions).
  * Everyday merchants: restaurants, cafes, bakeries, food delivery (TST*, SQ*, DoorDash, UberEats -> dining); pharmacies, doctors, dental, clinics, fitness (-> health); childcare, schools, kids' activities (-> child if available); hardware, contractors, home services (-> home-expense or housing); airlines, hotels (-> travel); gas, transit, parking, rideshare (-> transport); streaming, SaaS, cloud (-> subscriptions).
  * Transfers (kind=transfer): ACH/wire/online transfers to or from brokerages, investment platforms, HSAs, or savings/external bank accounts (e.g. Fidelity, Vanguard, Schwab, Robinhood, E*Trade, Morgan Stanley, Wealthfront, Betterment, Coinbase, TreasuryDirect) and credit-card bill payments (AUTOPAY, EPAY, PAYMENT THANK YOU, CRCARDPMT, CARDMEMBER) MUST use a kind=transfer category — NEVER classify brokerage/HSA transfers as health, housing, or misc expense.
  * Taxes & Inflows: Employer payroll/salary direct deposits AND government tax refunds (direction=inflow from IRS / State tax agencies returning over-withheld paycheck tax) -> income (kind=income); bank interest/dividends -> interest (kind=income); government tax payments (direction=outflow to IRS / State tax agencies) -> taxes (kind=expense, if available). Never assign a checking/savings deposit to an expense category.
- Reserve LOW confidence (< 0.65) ONLY for truly opaque items where payee or purpose cannot be inferred from the description: person-to-person transfers (Zelle, Venmo, PayPal to an individual person's name), paper checks, or unrecognizable cryptic codes.
- Keep merchant_key identical to the input merchant_key.`

func buildClassifyUserPrompt(categories []model.Category, items []categorizer.MerchantInput) string {
	catLines := make([]string, 0, len(categories))
	for _, cat := range categories {
		catLines = append(catLines, fmt.Sprintf("- %s (%s, kind=%s)", cat.ID, cat.Name, cat.Kind))
	}
	chunkJSON, _ := json.Marshal(items)
	return fmt.Sprintf("Available categories:\n%s\n\nMerchants to classify:\n%s",
		strings.Join(catLines, "\n"), string(chunkJSON))
}

// ClassifyBatch assigns SpendBox categories to a batch of unseen merchant inputs.
func (c *Classifier) ClassifyBatch(ctx context.Context, items []categorizer.MerchantInput, categories []model.Category) ([]categorizer.Suggestion, error) {
	if len(items) == 0 || len(categories) == 0 {
		return nil, nil
	}

	catByID := make(map[string]model.Category, len(categories))
	for _, cat := range categories {
		catByID[cat.ID] = cat
	}
	// Only accept suggestions for merchant keys we actually asked about: an LLM-invented key such as "A"
	// or "re:.*" would otherwise become a rule that captures every uncategorized transaction.
	asked := make(map[string]categorizer.MerchantInput, len(items))
	cleaned := make([]categorizer.MerchantInput, 0, len(items))
	for _, it := range items {
		it.MerchantKey = strings.TrimSpace(it.MerchantKey)
		if it.MerchantKey == "" || model.IsCheckMerchant(it.MerchantKey) {
			continue
		}
		asked[it.MerchantKey] = it
		cleaned = append(cleaned, it)
	}
	if len(cleaned) == 0 {
		return nil, nil
	}

	const batchSize = 25
	var all []categorizer.Suggestion
	for start := 0; start < len(cleaned); start += batchSize {
		end := start + batchSize
		if end > len(cleaned) {
			end = len(cleaned)
		}
		chunk := cleaned[start:end]
		userPrompt := buildClassifyUserPrompt(categories, chunk)

		var resp classifyResponse
		if err := c.client.ChatJSON(ctx, ClassifySystemPrompt, userPrompt, "merchant_classification", classifyJSONSchema, false, &resp); err != nil {
			return all, err
		}
		for _, s := range resp.Suggestions {
			s.MerchantKey = strings.TrimSpace(s.MerchantKey)
			s.CategoryID = strings.TrimSpace(s.CategoryID)
			cat, validCat := catByID[s.CategoryID]
			in, wasAsked := asked[s.MerchantKey]
			if s.MerchantKey == "" || !validCat || !wasAsked ||
				len(s.MerchantKey) < 3 || strings.HasPrefix(strings.ToLower(s.MerchantKey), "re:") ||
				!isCoherentLLMSuggestion(in, cat) {
				continue
			}
			all = append(all, s)
		}
	}
	return all, nil
}

// isCoherentLLMSuggestion enforces deterministic accounting invariants on auto-generated LLM suggestions
// so sign-blind or keyword-confused guesses never silently distort income or spending totals.
func isCoherentLLMSuggestion(in categorizer.MerchantInput, cat model.Category) bool {
	if model.IsCheckMerchant(in.MerchantKey) {
		return false
	}
	// Outflows/withdrawals are never income (prevents e.g. "INTEREST CHARGE" matching an interest-income category).
	if in.Direction == "outflow" && cat.Kind == model.KindIncome {
		return false
	}
	// Pure deposits into checking/savings are never retail expense refunds (prevents e.g. an April tax refund
	// deposit from landing in "misc" expense and artificially erasing spending).
	if in.Direction == "inflow" && (in.AccountType == model.AccountChecking || in.AccountType == model.AccountSavings) && cat.Kind == model.KindExpense {
		return false
	}
	// Unambiguous brokerage/custodian ACHs and credit-card bill payment markers must only map to transfer.
	if looksLikeTransferCounterparty(in) && cat.Kind != model.KindTransfer {
		return false
	}
	return true
}

var (
	transferMarkerKeywords = []string{
		"CRCARDPMT", "CARDMEMBER SERV", "CREDIT CRD", "EPAYMENT",
		"ONLINE TRANSFER", "ACH TRANSFER", "WIRE TRANSFER",
	}
	brokerageCustodianKeywords = []string{
		"FIDELITY", "FID BKG", "VANGUARD", "SCHWAB", "ROBINHOOD",
		"ETRADE", "E*TRADE", "WEALTHFRONT", "BETTERMENT", "TREASURYDIRECT",
		"MORGAN STANLEY", "MERRILL", "INTERACTIVE BROKERS", "COINBASE", "WEBULL",
	}
)

func looksLikeTransferCounterparty(in categorizer.MerchantInput) bool {
	u := strings.ToUpper(in.MerchantKey + " " + in.SampleDescription)
	for _, kw := range transferMarkerKeywords {
		if strings.Contains(u, kw) {
			return true
		}
	}
	if in.AccountType != model.AccountCreditCard {
		for _, kw := range brokerageCustodianKeywords {
			if strings.Contains(u, kw) {
				return true
			}
		}
	}
	return false
}

var classifyJSONSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"suggestions": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"merchant_key": map[string]any{"type": "string"},
					"category_id":  map[string]any{"type": "string"},
					"confidence":   map[string]any{"type": "number"},
					"clean_name":   map[string]any{"type": "string"},
				},
				"required":             []string{"merchant_key", "category_id", "confidence"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"suggestions"},
	"additionalProperties": false,
}
