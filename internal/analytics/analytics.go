package analytics

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"spendbox/internal/model"
)

// Granularity controls time bucketing in analytics views.
type Granularity string

const (
	GranularityMonthly   Granularity = "monthly"
	GranularityQuarterly Granularity = "quarterly"
	GranularityYearly    Granularity = "yearly"
)

// PeriodBucket aggregates cashflow and per-category net spend for one month, quarter, or year.
type PeriodBucket struct {
	Period                    string           `json:"period"` // "2026-11", "2026-Q4", "2026"
	IncomeCents               int64            `json:"income_cents"`
	NetSpendCents             int64            `json:"net_spend_cents"` // Positive number representing net spending (refunds netted)
	NetSavingsCents           int64            `json:"net_savings_cents"`
	SavingsRatePct            float64          `json:"savings_rate_pct"`
	TransfersCents            int64            `json:"transfers_cents"`
	ExternalTransfersInCents  int64            `json:"external_transfers_in_cents"`  // Unpaired transfer inflows (>0)
	ExternalTransfersOutCents int64            `json:"external_transfers_out_cents"` // Unpaired transfer outflows (positive magnitude)
	NetExternalTransfersCents int64            `json:"net_external_transfers_cents"` // In - Out (+ = net pulled in, - = net sent out)
	UncategorizedCnt          int              `json:"uncategorized_count"`
	CategorySpend             map[string]int64 `json:"category_spend"` // category_id -> positive net spend cents
}

// CategorySummary summarizes spending for a single category over the selected window.
type CategorySummary struct {
	CategoryID    string  `json:"category_id"`
	Name          string  `json:"name"`
	Color         string  `json:"color"`
	NetSpendCents int64   `json:"net_spend_cents"`
	SharePct      float64 `json:"share_pct"`
	TxCount       int     `json:"tx_count"`
}

// SummaryResponse is returned by GET /api/summary.
type SummaryResponse struct {
	Granularity               Granularity       `json:"granularity"`
	SelectedPeriod            string            `json:"selected_period"` // "all" or specific period bucket
	AvailablePeriods          []string          `json:"available_periods"`
	TotalIncomeCents          int64             `json:"total_income_cents"`
	TotalSpendCents           int64             `json:"total_spend_cents"`
	NetSavingsCents           int64             `json:"net_savings_cents"`
	SavingsRatePct            float64           `json:"savings_rate_pct"`
	ExternalTransfersInCents  int64             `json:"external_transfers_in_cents"`
	ExternalTransfersOutCents int64             `json:"external_transfers_out_cents"`
	NetExternalTransfersCents int64             `json:"net_external_transfers_cents"`
	UncategorizedCnt          int               `json:"uncategorized_count"`
	StatementCount            int               `json:"statement_count"`
	TransactionCount          int               `json:"transaction_count"`
	Periods                   []PeriodBucket    `json:"periods"`
	Categories                []CategorySummary `json:"categories"`
}

// PeriodKey converts a YYYY-MM-DD transaction date into a monthly, quarterly, or yearly key.
func PeriodKey(txDate string, g Granularity) string {
	if len(txDate) < 7 {
		return "unknown"
	}
	year := txDate[:4]
	month, _ := strconv.Atoi(txDate[5:7])
	switch g {
	case GranularityYearly:
		return year
	case GranularityQuarterly:
		q := (month-1)/3 + 1
		if q < 1 || q > 4 {
			q = 1
		}
		return fmt.Sprintf("%s-Q%d", year, q)
	default:
		return txDate[:7]
	}
}

// Compute builds Monthly, Quarterly, or Yearly spending and category breakdowns.
// Rules:
//   - Grouped by transaction date (not statement closing date).
//   - Transfers are excluded from Income and Spending totals.
//   - Credits/refunds categorized under an Expense category net against that category's spend.
//   - Uncategorized outflows count toward NetSpendCents under "uncategorized" so no dollar disappears.
func Compute(txs []model.Transaction, categories []model.Category, g Granularity, selectedPeriod string, statementCount int) SummaryResponse {
	if g != GranularityMonthly && g != GranularityQuarterly && g != GranularityYearly {
		g = GranularityMonthly
	}
	catByID := make(map[string]model.Category, len(categories))
	for _, c := range categories {
		catByID[c.ID] = c
	}

	bucketMap := make(map[string]*PeriodBucket)
	for _, tx := range txs {
		pk := PeriodKey(tx.Date, g)
		b, ok := bucketMap[pk]
		if !ok {
			b = &PeriodBucket{
				Period:        pk,
				CategorySpend: make(map[string]int64),
			}
			bucketMap[pk] = b
		}
		cat, hasCat := catByID[tx.CategoryID]
		if !hasCat {
			b.UncategorizedCnt++
			if tx.AmountCents < 0 {
				spend := -tx.AmountCents
				b.NetSpendCents += spend
				b.CategorySpend["uncategorized"] += spend
			} else {
				// Positive uncategorized credit: net against uncategorized until labeled
				b.NetSpendCents -= tx.AmountCents
				b.CategorySpend["uncategorized"] -= tx.AmountCents
			}
			continue
		}

		switch cat.Kind {
		case model.KindTransfer:
			if tx.AmountCents < 0 {
				b.TransfersCents += -tx.AmountCents
				if tx.TransferPairID == "" {
					b.ExternalTransfersOutCents += -tx.AmountCents
				}
			} else if tx.AmountCents > 0 && tx.TransferPairID == "" {
				b.ExternalTransfersInCents += tx.AmountCents
			}
		case model.KindIncome:
			b.IncomeCents += tx.AmountCents
		default: // KindExpense (refunds/credits net against the expense category)
			net := -tx.AmountCents
			b.NetSpendCents += net
			b.CategorySpend[cat.ID] += net
		}
	}

	periods := make([]PeriodBucket, 0, len(bucketMap))
	avail := make([]string, 0, len(bucketMap))
	for _, b := range bucketMap {
		b.NetSavingsCents = b.IncomeCents - b.NetSpendCents
		b.NetExternalTransfersCents = b.ExternalTransfersInCents - b.ExternalTransfersOutCents
		if b.IncomeCents > 0 {
			b.SavingsRatePct = float64(b.NetSavingsCents) * 100 / float64(b.IncomeCents)
		}
		periods = append(periods, *b)
		avail = append(avail, b.Period)
	}
	sort.Slice(periods, func(i, j int) bool { return periods[i].Period < periods[j].Period })
	sort.Slice(avail, func(i, j int) bool { return avail[i] > avail[j] }) // newest first for selector

	if selectedPeriod == "" {
		selectedPeriod = "all"
	}

	// Compute totals and category breakdown for selectedPeriod ("all" or specific period).
	catNet := make(map[string]int64)
	catCount := make(map[string]int)
	var totalIncome, totalSpend, extIn, extOut int64
	var uncatCount, txCount int

	for _, tx := range txs {
		pk := PeriodKey(tx.Date, g)
		if selectedPeriod != "all" && pk != selectedPeriod {
			continue
		}
		txCount++
		cat, hasCat := catByID[tx.CategoryID]
		if !hasCat {
			uncatCount++
			net := -tx.AmountCents
			totalSpend += net
			catNet["uncategorized"] += net
			catCount["uncategorized"]++
			continue
		}
		switch cat.Kind {
		case model.KindTransfer:
			// Excluded from income/spend totals; track unpaired external transfers separately.
			if tx.TransferPairID == "" {
				if tx.AmountCents < 0 {
					extOut += -tx.AmountCents
				} else if tx.AmountCents > 0 {
					extIn += tx.AmountCents
				}
			}
		case model.KindIncome:
			totalIncome += tx.AmountCents
		default:
			net := -tx.AmountCents
			totalSpend += net
			catNet[cat.ID] += net
			catCount[cat.ID]++
		}
	}

	var catSummaries []CategorySummary
	for id, net := range catNet {
		if net == 0 && catCount[id] == 0 {
			continue
		}
		name := "Uncategorized"
		color := "#f43f5e"
		if c, ok := catByID[id]; ok {
			name = c.Name
			if c.Color != "" {
				color = c.Color
			}
		}
		share := 0.0
		if totalSpend > 0 && net > 0 {
			share = float64(net) * 100 / float64(totalSpend)
		}
		catSummaries = append(catSummaries, CategorySummary{
			CategoryID:    id,
			Name:          name,
			Color:         color,
			NetSpendCents: net,
			SharePct:      share,
			TxCount:       catCount[id],
		})
	}
	sort.Slice(catSummaries, func(i, j int) bool {
		if catSummaries[i].NetSpendCents != catSummaries[j].NetSpendCents {
			return catSummaries[i].NetSpendCents > catSummaries[j].NetSpendCents
		}
		return strings.Compare(catSummaries[i].Name, catSummaries[j].Name) < 0
	})

	netSavings := totalIncome - totalSpend
	savingsRate := 0.0
	if totalIncome > 0 {
		savingsRate = float64(netSavings) * 100 / float64(totalIncome)
	}

	return SummaryResponse{
		Granularity:               g,
		SelectedPeriod:            selectedPeriod,
		AvailablePeriods:          avail,
		TotalIncomeCents:          totalIncome,
		TotalSpendCents:           totalSpend,
		NetSavingsCents:           netSavings,
		SavingsRatePct:            savingsRate,
		ExternalTransfersInCents:  extIn,
		ExternalTransfersOutCents: extOut,
		NetExternalTransfersCents: extIn - extOut,
		UncategorizedCnt:          uncatCount,
		StatementCount:            statementCount,
		TransactionCount:          txCount,
		Periods:                   periods,
		Categories:                catSummaries,
	}
}
