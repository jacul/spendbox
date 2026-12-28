package main

import (
	"fmt"
	"log"
	"math/rand"
	"path/filepath"
	"sort"
	"time"

	"spendbox/internal/model"
	"spendbox/internal/pdf"
)

// demoMonths is the number of monthly statements for each demo account. The last one closes in November 2026.
const demoMonths = 24

func demoAccounts() []model.Account {
	return []model.Account{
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
}

// demoRow is one statement line. Checking: money in is positive. Credit card: a purchase is positive.
type demoRow struct {
	day   int
	desc  string
	cents int64
}

// seedDemoPDFs writes two years of synthetic Checking and Credit Card PDFs, and one PDF with wrong totals.
// All names and amounts are invented. The fixed seed gives the same data for each start.
func seedDemoPDFs(inbox string) {
	rng := rand.New(rand.NewSource(20261130))
	first := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1-demoMonths, 0)
	bank, card := int64(1200000), int64(128460) // balances before the first statement

	for i := range demoMonths {
		month := first.AddDate(0, i, 0)

		rows := demoCheckingRows(rng, month, card)
		in, out := demoTotals(rows)
		closing := month.AddDate(0, 1, -1)
		writeDemoPDF(inbox, month.Format("raw_checking_2006_01.pdf"), []string{
			"Horizon Bank - Monthly Checking Statement",
			"Account Number: XXXX-4401",
			"Statement Closing Date: " + closing.Format(time.DateOnly),
			"Beginning Balance: $" + demoMoney(bank),
			"Total Deposits: $" + demoMoney(in),
			"Total Withdrawals: $" + demoMoney(out),
			"Ending Balance: $" + demoMoney(bank+in-out),
		}, month, rows, true)
		bank += in - out

		rows = demoCardRows(rng, month, card)
		purchases, credits := demoTotals(rows)
		writeDemoPDF(inbox, month.Format("raw_cc_2006_01.pdf"), []string{
			"Summit Card - Monthly Credit Card Statement",
			"Account Ending In: 8821",
			"Statement Closing Date: " + month.AddDate(0, 0, 27).Format(time.DateOnly),
			"Previous Balance: $" + demoMoney(card),
			"Payments & Credits: $" + demoMoney(credits),
			"Total Purchases: $" + demoMoney(purchases),
			"New Balance: $" + demoMoney(card+purchases-credits),
		}, month, rows, false)
		card += purchases - credits
	}

	// This PDF has a wrong total on purpose, to show the NeedsReview check.
	month := first.AddDate(0, demoMonths, 0)
	writeDemoPDF(inbox, "broken_checksum_sample.pdf", []string{
		"Summit Card - Monthly Credit Card Statement",
		"Account Ending In: 8821",
		"Statement Closing Date: " + month.AddDate(0, 0, 4).Format(time.DateOnly),
		"Previous Balance: $" + demoMoney(card),
		"Payments & Credits: $0.00",
		"Total Purchases: $250.00",
		"New Balance: $" + demoMoney(card+25000),
	}, month, []demoRow{{1, "TRADER JOE'S #114", 18750}}, false)
}

func demoCheckingRows(rng *rand.Rand, month time.Time, cardBalance int64) []demoRow {
	m := month.Month()
	pay, rent := int64(310000), int64(-210000)
	if month.Year() >= 2026 {
		pay = 328000 // raise
	}
	if !month.Before(time.Date(2025, time.September, 1, 0, 0, 0, 0, time.UTC)) {
		rent = -220000 // new lease
	}
	power := between(rng, 5500, 8000)
	switch m {
	case time.December, time.January, time.February:
		power += 7000 // heating
	case time.July, time.August:
		power += 4500 // cooling
	}
	rows := []demoRow{
		{1, "ACME CORP DIRECT DEPOSIT", pay},
		{3, "OAKWOOD APARTMENTS RENT", rent},
		{8, "VERIZON WIRELESS", -7000},
		{12, "FIBERNET INTERNET", -8000},
		{15, "ACME CORP DIRECT DEPOSIT", pay},
		{16, "VANGUARD BUY INVESTMENT", -50000},
		{18, "PG&E WEB ONLINE", -power},
		{25, "SUMMIT CARD AUTOPAY", -cardBalance},
		{month.AddDate(0, 1, -1).Day(), "INTEREST PAID", between(rng, 900, 2400)},
	}
	switch m {
	case time.March:
		rows = append(rows, demoRow{14, "ACME CORP BONUS PAYROLL", 240000})
	case time.April:
		rows = append(rows, demoRow{11, "IRS TREAS 310 TAX REF", 86400})
	}
	// These rows have no rule, so they appear in the Label Queue.
	if m%3 == 0 {
		rows = append(rows, demoRow{10, "VENMO PAYMENT", -between(rng, 2500, 14000)})
	}
	if m == time.February || m == time.August {
		number := 1040 + 2*(month.Year()-2025) + int(m)/8
		rows = append(rows, demoRow{20, fmt.Sprintf("CHECK #%d", number), -between(rng, 9000, 32000)})
	}
	return rows
}

func demoCardRows(rng *rand.Rand, month time.Time, balance int64) []demoRow {
	rows := []demoRow{{26, "PAYMENT THANK YOU", -balance}}
	// add makes from minN to maxN purchases on random days, before the statement closes.
	add := func(desc string, minN, maxN int, low, high int64) {
		for range minN + rng.Intn(maxN-minN+1) {
			rows = append(rows, demoRow{1 + rng.Intn(27), desc, between(rng, low, high)})
		}
	}
	add("TRADER JOE'S #114", 2, 4, 5500, 13500)
	add("WHOLE FOODS MARKET", 1, 2, 4800, 14500)
	add("COSTCO WHSE #0412", 0, 1, 11000, 23000)
	add("SQ *BLUE BOTTLE COFFEE", 1, 3, 600, 1800)
	add("CHIPOTLE 2214", 0, 2, 1200, 2800)
	add("DOORDASH *THAI BASIL", 0, 2, 2400, 5800)
	add("SHELL OIL 57442", 1, 2, 3800, 6200)
	add("UBER *TRIP", 0, 2, 1100, 3400)
	add("AMZN MKTP US*9A2B1", 1, 3, 1200, 9500)
	add("CVS/PHARMACY #221", 0, 1, 800, 4500)
	add("AMC THEATRES 1184", 0, 1, 1800, 4400)

	streaming := int64(1549)
	if month.Year() >= 2026 {
		streaming = 1799
	}
	if month.Year() == 2026 && month.Month() >= time.November {
		streaming = 1999
	}
	rows = append(rows, demoRow{26, "SPOTIFY USA", 1600}, demoRow{9, "NETFLIX.COM", streaming}, demoRow{5, "PLANET FITNESS", 2499})

	// The last months show the notices on the Overview: a new bill, a higher price, and a double charge.
	if !month.Before(time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)) {
		rows = append(rows, demoRow{19, "DISNEY PLUS", 1199})
	}
	if month.Equal(time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)) {
		rows = append(rows, demoRow{14, "TICKETMASTER", 8640}, demoRow{15, "TICKETMASTER", 8640})
	}

	m := month.Month()
	switch m {
	case time.March:
		add("DELTA AIR LINES", 1, 1, 28000, 42000)
	case time.July:
		add("DELTA AIR LINES", 2, 2, 31000, 48000)
		add("AIRBNB HMQX2", 1, 1, 62000, 98000)
	case time.November:
		add("BEST BUY 00311", 1, 1, 14000, 52000)
	case time.December:
		add("ETSY.COM", 2, 3, 2500, 9000)
		add("NORDSTROM 0338", 1, 1, 9000, 24000)
		add("DELTA AIR LINES", 1, 1, 34000, 52000)
	}
	if m%2 == 0 {
		amount := between(rng, 4500, 19500)
		rows = append(rows, demoRow{12, "TARGET 0002491", amount})
		if m%4 == 0 {
			rows = append(rows, demoRow{20, "TARGET 0002491 RETURN", -amount / 3})
		}
	}

	// These merchants have no rule, so they appear in the Label Queue.
	add("TST* RAMEN NAYA", 0, 1, 2800, 8400)
	if m%3 == 2 {
		add("TST* HAKATA SUSHI", 1, 1, 6500, 11900)
	}
	if month.Year() >= 2026 {
		rows = append(rows, demoRow{7, "HARBOR YOGA STUDIO", 6800})
	}
	if m == time.May || m == time.October {
		add("GREENLEAF DENTAL GROUP", 1, 1, 9500, 21000)
	}
	return rows
}

// between returns a random amount in cents, from low up to and including high.
func between(rng *rand.Rand, low, high int64) int64 {
	return low + rng.Int63n(high-low+1)
}

// demoTotals adds the positive and the negative rows. Both results are positive.
func demoTotals(rows []demoRow) (plus, minus int64) {
	for _, r := range rows {
		if r.cents > 0 {
			plus += r.cents
		} else {
			minus -= r.cents
		}
	}
	return plus, minus
}

// demoMoney formats cents as "1,234.56".
func demoMoney(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	if cents >= 100000 {
		return fmt.Sprintf("%s%d,%03d.%02d", sign, cents/100000, cents/100%1000, cents%100)
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

func writeDemoPDF(inbox, name string, header []string, month time.Time, rows []demoRow, showPlus bool) {
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].day < rows[j].day })
	lines := append(header, "")
	for _, r := range rows {
		amount := demoMoney(r.cents)
		if showPlus && r.cents > 0 {
			amount = "+" + amount
		}
		lines = append(lines, fmt.Sprintf("%s-%02d   %-34s %14s", month.Format("2006-01"), r.day, r.desc, amount))
	}
	if err := pdf.WriteSyntheticPDF(filepath.Join(inbox, name), lines); err != nil {
		log.Fatalf("seed %s: %v", name, err)
	}
}
