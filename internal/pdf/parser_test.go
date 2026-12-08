package pdf

import (
	"strings"
	"testing"

	"spendbox/internal/config"
	"spendbox/internal/model"
)

func TestDeclarativeSectionedConsolidatedStatement(t *testing.T) {
	layout := strings.Join([]string{
		"                                      February 12, 2026 through March 11, 2026",
		"Sample National Bank, N.A.",
		"Primary Account: XXXX-XXXX-4401",
		"",
		"CONSOLIDATED BALANCE SUMMARY",
		"Sample Total Checking       00004401       $1,000.00      $1,450.00",
		"Sample Savings              00009901         $500.00        $495.00",
		"",
		"SAMPLE TOTAL CHECKING",
		"CHECKING SUMMARY",
		"Beginning Balance                          $1,000.00",
		"Deposits and Additions                      1,200.00",
		"Checks Paid                                  -250.00",
		"ATM & Debit Card Withdrawals                 -150.00",
		"Electronic Withdrawals                       -350.00",
		"Ending Balance                             $1,450.00",
		"",
		"DEPOSITS AND ADDITIONS",
		"DATE       DESCRIPTION                       AMOUNT",
		"02/13      ACME PAYROLL                     $700.00",
		"02/27      ACME PAYROLL                      500.00",
		"Total Deposits and Additions              $1,200.00",
		"",
		"CHECKS PAID",
		"CHECK NO.   DESCRIPTION     DATE PAID       AMOUNT",
		"1001         ^              02/27           $100.00",
		"1002        * ^             03/06            150.00",
		"Total Checks Paid                           $250.00",
		"",
		"ATM & DEBIT CARD WITHDRAWALS",
		"DATE       DESCRIPTION                       AMOUNT",
		"02/17      GROCERY MART #12                 $150.00",
		"Total ATM & Debit Card Withdrawals          $150.00",
		"",
		"ELECTRONIC WITHDRAWALS",
		"DATE       DESCRIPTION                       AMOUNT",
		"02/20      UTILITY AUTOPAY                  $200.00",
		"02/25",
		"*end*electronic withdrawal",
		"           SPLIT ROW STREAMING                25.00",
		"Page 2 of 3",
		"(continued)",
		"ELECTRONIC WITHDRAWALS",
		"DATE       DESCRIPTION                       AMOUNT",
		"03/06      CARD PAYMENT                      125.00",
		"Total Electronic Withdrawals                $350.00",
		"",
		"SAMPLE SAVINGS",
		"SAVINGS SUMMARY",
		"Beginning Balance                            $500.00",
		"Fees                                           -5.00",
		"Ending Balance                               $495.00",
	}, "\n")

	profileCfg := config.ParserConfig{
		Name:                  "sectioned_checking",
		AccountType:           "checking",
		BlockStartRegex:       `(?im)^\s*SAMPLE TOTAL CHECKING\s*$`,
		BlockEndRegex:         `(?im)^\s*SAMPLE SAVINGS\s*$`,
		ClosingDateRegex:      `(?i)\bthrough\s+([A-Za-z]+\s+\d{1,2},\s+\d{4})`,
		ClosingDateLayout:     "auto",
		DateLayout:            "auto",
		BeginningBalanceRegex: `(?im)^\s*Beginning\s+Balance\s+\$?([\d,]+\.\d{2})\s*$`,
		EndingBalanceRegex:    `(?im)^\s*Ending\s+Balance\s+\$?([\d,]+\.\d{2})\s*$`,
		TotalCreditsRegex:     `(?im)^\s*Deposits\s+and\s+Additions\s+\+?\$?([\d,]+\.\d{2})\s*$`,
		TotalDebitsRegexes: []string{
			`(?im)^\s*Checks\s+Paid\s+-?\$?([\d,]+\.\d{2})\s*$`,
			`(?im)^\s*ATM\s*&\s*Debit\s+Card\s+Withdrawals\s+-?\$?([\d,]+\.\d{2})\s*$`,
			`(?im)^\s*Electronic\s+Withdrawals\s+-?\$?([\d,]+\.\d{2})\s*$`,
		},
		Sections: []config.ParserSection{
			{
				Name:       "deposits",
				StartRegex: `(?i)^\s*DEPOSITS AND ADDITIONS\s*$`,
				EndRegex:   `(?i)^\s*(?:Total Deposits and Additions|\*end\*deposits)`,
				SignMode:   "credit",
				RowRegex:   `^\s*(\d{2}/\d{2})\s{2,}(.+?)\s{2,}\$?([\d,]+\.\d{2})\s*$`,
			},
			{
				Name:       "checks",
				StartRegex: `(?i)^\s*CHECKS PAID\s*$`,
				EndRegex:   `(?i)^\s*(?:Total Checks Paid|\*end\*checks)`,
				SignMode:   "debit",
				DescPrefix: "Check #",
				RowRegex:   `^\s*(?P<desc>\d+)\s+(?:[\*\^\s]+|.+?)\s+(?P<date>\d{2}/\d{2})\s+\$?(?P<amount>[\d,]+\.\d{2})\s*$`,
			},
			{
				Name:       "atm_debit",
				StartRegex: `(?i)^\s*ATM & DEBIT CARD WITHDRAWALS\s*$`,
				EndRegex:   `(?i)^\s*(?:Total ATM & Debit Card Withdrawals|\*end\*atm)`,
				SignMode:   "debit",
				RowRegex:   `^\s*(\d{2}/\d{2})\s{2,}(.+?)\s{2,}\$?([\d,]+\.\d{2})\s*$`,
			},
			{
				Name:       "electronic",
				StartRegex: `(?i)^\s*ELECTRONIC WITHDRAWALS\s*$`,
				EndRegex:   `(?i)^\s*Total Electronic Withdrawals\b`,
				SignMode:   "debit",
				RowRegex:   `^\s*(\d{2}/\d{2})\s{2,}(.+?)\s{2,}\$?([\d,]+\.\d{2})\s*$`,
			},
		},
	}

	p, err := NewDeclarativeProfile(profileCfg)
	if err != nil {
		t.Fatalf("compile profile: %v", err)
	}
	acct := model.Account{
		Slug:        "sample-checking",
		Name:        "Sample Checking",
		Institution: "Sample National Bank",
		Type:        model.AccountChecking,
		Last4:       "4401",
	}
	parsed, err := p.Parse(acct, layout)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if parsed.StatementMonth != "2026-03" || parsed.ClosingDate != "2026-03-11" {
		t.Fatalf("unexpected closing date: month=%s date=%s", parsed.StatementMonth, parsed.ClosingDate)
	}
	if len(parsed.Transactions) != 8 {
		t.Fatalf("expected 8 transactions, got %d: %+v", len(parsed.Transactions), parsed.Transactions)
	}
	if !parsed.Reconciliation.Passed {
		t.Fatalf("expected reconciliation pass, got: %+v", parsed.Reconciliation)
	}
	if parsed.Transactions[2].Description != "Check #1001" || parsed.Transactions[2].AmountCents != -10000 || parsed.Transactions[2].MerchantKey != "CHECK #1001" {
		t.Fatalf("unexpected check row: %+v", parsed.Transactions[2])
	}
	if NormalizeMerchant("Check # 0098") != "CHECK #98" ||
		NormalizeMerchant("TRADER JOE'S #114") != "TRADER JOE'S" ||
		NormalizeMerchant("AMZN MKTP US*9A2B1") != "AMAZON" ||
		NormalizeMerchant("AMAZON PRIME*1A2B3C") != "AMAZON PRIME" ||
		NormalizeMerchant("UBER *EATS") != "UBER *EATS" ||
		NormalizeMerchant("APLPAY TRADER JOE'S #114") != "TRADER JOE'S" {
		t.Fatalf("unexpected NormalizeMerchant behavior")
	}
	if parsed.Transactions[6].Date != "2026-02-25" || parsed.Transactions[6].Description != "SPLIT ROW STREAMING" || parsed.Transactions[6].AmountCents != -2500 {
		t.Fatalf("unexpected split-date row: %+v", parsed.Transactions[6])
	}
}

func TestDeclarativeSubDollarAndCreditBalanceAndTotalMerchant(t *testing.T) {
	layout := strings.Join([]string{
		"Opening/Closing Date   01/18/26 - 02/17/26",
		"ACCOUNT SUMMARY",
		"Previous Balance              -$10.00",
		"Payment, Credits               $0.00",
		"Purchases                     +$10.75",
		"New Balance                    $0.75",
		"ACCOUNT ACTIVITY",
		"PURCHASE",
		"01/20   TOTAL WINE #101        10.00",
		"02/01   MICRO APP FEE            .75",
		"2026 Totals Year-to-Date",
	}, "\n")

	cfg := config.ParserConfig{
		Name:                  "subdollar_cc",
		AccountType:           "credit_card",
		ClosingDateRegex:      `(?i)Opening/Closing\s+Date\s+\d{2}/\d{2}/\d{2}\s*-\s*(\d{2}/\d{2}/\d{2})`,
		ClosingDateLayout:     "auto",
		DateLayout:            "auto",
		SignMode:              "cc_positive_is_spend",
		BeginningBalanceRegex: `(?im)^\s*Previous\s+Balance\s+(-?\$?[\d,]*\.\d{2})\s*$`,
		EndingBalanceRegex:    `(?im)^\s*New\s+Balance\s+(-?\$?[\d,]*\.\d{2})\s*$`,
		TotalCreditsRegex:     `(?im)^\s*Payment,\s*Credits\s+-?\$?([\d,]*\.\d{2})\s*$`,
		TotalDebitsRegex:      `(?im)^\s*Purchases\s+\+?\$?([\d,]*\.\d{2})\s*$`,
		Sections: []config.ParserSection{
			{
				Name:       "activity",
				StartRegex: `(?i)^\s*ACCOUNT ACTIVITY\s*$`,
				EndRegex:   `(?i)^\s*20\d\d\s+Totals\s+Year-to-Date`,
				SignMode:   "cc_positive_is_spend",
				RowRegex:   `^\s*(?P<date>\d{2}/\d{2})\s{2,}(?P<desc>.+?)\s{2,}(?P<amount>-?[\d,]*\.\d{2})\s*$`,
			},
		},
	}

	p, err := NewDeclarativeProfile(cfg)
	if err != nil {
		t.Fatalf("compile profile: %v", err)
	}
	acct := model.Account{Slug: "test-cc", Type: model.AccountCreditCard}
	parsed, err := p.Parse(acct, layout)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if !parsed.Reconciliation.Passed {
		t.Fatalf("expected reconciliation pass, got %+v", parsed.Reconciliation)
	}
	if len(parsed.Transactions) != 2 {
		t.Fatalf("expected 2 transactions, got %d: %+v", len(parsed.Transactions), parsed.Transactions)
	}
	if parsed.Transactions[0].Description != "TOTAL WINE #101" || parsed.Transactions[1].AmountCents != -75 {
		t.Fatalf("unexpected rows: %+v", parsed.Transactions)
	}
}

func TestReconcileNettedReversalPassesWhileMissedPairFails(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	// Issuer printed Purchases=$100.00 and Payments/Credits=-$85.00 (net of a $100 payment + $15 offer clawback).
	totals := model.StatementTotals{
		BeginningBalanceCents: i64(10000),
		EndingBalanceCents:    i64(11500),
		TotalDebitsCents:      i64(10000),
		TotalCreditsCents:     i64(8500),
	}
	// Gross extracted rows: $100 purchase, $15 clawback debit, $100 payment credit -> balance=$115, debDiff=+$15, credDiff=+$15.
	gross := []model.Transaction{
		{AmountCents: -10000},
		{AmountCents: -1500},
		{AmountCents: 10000},
	}
	res := Reconcile(model.AccountCreditCard, gross, totals)
	if !res.Passed || res.Warning == "" {
		t.Fatalf("expected netted reversal to reconcile with warning, got: %+v", res)
	}

	// Unrelated extra rows that merely sum to +$15 without a single $15 reversal row must fail.
	noMatchingRow := []model.Transaction{
		{AmountCents: -10000},
		{AmountCents: -900},
		{AmountCents: -600},
		{AmountCents: 10000},
	}
	if r := Reconcile(model.AccountCreditCard, noMatchingRow, totals); r.Passed {
		t.Fatalf("expected multi-row offset without matching single reversal tx to fail, got: %+v", r)
	}

	// A single subtotal alone (leaving the opposite side and balances unchecked) must fail.
	onlyDebits := model.StatementTotals{TotalDebitsCents: i64(10000)}
	if r := Reconcile(model.AccountCreditCard, []model.Transaction{{AmountCents: -10000}}, onlyDebits); r.Passed {
		t.Fatalf("expected single-subtotal reconciliation to fail, got: %+v", r)
	}

	// Missed equal debit+credit pair (negative identical diffs) must STILL fail.
	missed := []model.Transaction{
		{AmountCents: -9000},
		{AmountCents: 7500},
	}
	bad := Reconcile(model.AccountCreditCard, missed, totals)
	if bad.Passed {
		t.Fatalf("expected missed debit+credit pair to fail reconciliation, got: %+v", bad)
	}

	// Strict integer amount parser must reject float quirks.
	for _, badAmt := range []string{"NaN", "Inf", "-Inf", "1e5", "1.234", ""} {
		if _, err := parseAmountCents(badAmt); err == nil {
			t.Fatalf("expected parseAmountCents(%q) to fail", badAmt)
		}
	}
}
