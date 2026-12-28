package analytics

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"spendbox/internal/model"
)

var testCategories = []model.Category{
	{ID: "food", Name: "Food", Kind: model.KindExpense},
	{ID: "home", Name: "Home", Kind: model.KindExpense},
	{ID: "fun", Name: "Fun", Kind: model.KindExpense},
	{ID: "pay", Name: "Pay", Kind: model.KindIncome},
	{ID: "transfer", Name: "Transfer", Kind: model.KindTransfer},
}

// book collects invented transactions and statements for the tests.
type book struct {
	txs        []model.Transaction
	statements []*model.Statement
}

func (b *book) add(date, merchant, category string, cents int64) {
	b.txs = append(b.txs, model.Transaction{
		ID: fmt.Sprint("tx-", len(b.txs)), AccountSlug: "card", Date: date, Description: merchant, MerchantKey: merchant, AmountCents: cents, CategoryID: category,
	})
}

func (b *book) closing(account string, dates ...string) {
	for _, d := range dates {
		b.statements = append(b.statements, &model.Statement{AccountSlug: account, ClosingDate: d, StatementMonth: d[:7]})
	}
}

// steadyYear has 12 months from January 2025 with rent, one phone bill, four food purchases, and pay.
func steadyYear() *book {
	b := &book{}
	for m := time.January; m <= time.December; m++ {
		month := fmt.Sprintf("2025-%02d", m)
		b.add(month+"-02", "RENT", "home", -200000)
		b.add(month+"-09", "PHONE", "home", -5000)
		for i, d := range []string{"04", "11", "17", "26"} {
			b.add(month+"-"+d, "MARKET", "food", -int64(9000+700*((int(m)*3+i*5)%7)))
		}
		b.add(month+"-15", "ACME", "pay", 500000)
		last := monthStart(month).AddDate(0, 1, -1).Format(time.DateOnly)
		b.closing("card", last)
	}
	return b
}

func (b *book) insights(g Granularity, period string) Insights {
	return ComputeInsights(b.txs, testCategories, b.statements, g, period)
}

func categoryOf(t *testing.T, in Insights, id string) CategoryChange {
	t.Helper()
	i := slices.IndexFunc(in.Categories, func(c CategoryChange) bool { return c.CategoryID == id })
	if i < 0 {
		t.Fatalf("category %s is missing in %+v", id, in.Categories)
	}
	return in.Categories[i]
}

func kindsOf(in Insights) (kinds []NoticeKind) {
	for _, n := range in.Notices {
		kinds = append(kinds, n.Kind)
	}
	return kinds
}

func TestNormalMonthHasNothingToReport(t *testing.T) {
	in := steadyYear().insights(GranularityMonthly, "")
	if in.Period != "2025-12" || !in.Complete {
		t.Fatalf("got period %s, complete %v; want the latest complete month", in.Period, in.Complete)
	}
	if in.Spend.Status != StatusUsual || in.Kept.Status != StatusUsual {
		t.Errorf("a normal month must be usual: spend %+v, kept %+v", in.Spend, in.Kept)
	}
	if in.Repeating.Cents != 205000 {
		t.Errorf("repeating bills are %d, want rent and phone, 205000", in.Repeating.Cents)
	}
	if in.Repeating.Cents+in.Flexible.Cents != in.Spend.Cents || in.Income.Cents-in.Spend.Cents != in.Kept.Cents {
		t.Errorf("the parts do not add up: %+v", in)
	}
	if len(in.Notices) != 0 {
		t.Errorf("unexpected notices: %+v", in.Notices)
	}
	basis := 0
	for _, p := range in.Periods {
		if p.InBasis {
			basis++
		}
	}
	if basis != 11 {
		t.Errorf("%d months define the usual range, want 11", basis)
	}
}

func TestDifferenceNamesTheMerchant(t *testing.T) {
	b := steadyYear()
	b.add("2025-07-12", "AIRLINE", "fun", -30000)
	b.add("2025-12-12", "AIRLINE", "fun", -90000)
	b.add("2025-12-13", "CORNER SHOP", "fun", -1000)
	in := b.insights(GranularityMonthly, "2025-12")
	if in.Spend.Status != StatusHigher {
		t.Errorf("spend status is %q, want higher: %+v", in.Spend.Status, in.Spend)
	}
	fun := in.Categories[0]
	if fun.CategoryID != "fun" || fun.Status != StatusHigher || fun.DiffCents != 91000 {
		t.Fatalf("the largest difference must be first: %+v", in.Categories)
	}
	if len(fun.Drivers) != 1 || fun.Drivers[0].Merchant != "AIRLINE" || fun.Drivers[0].LastBefore != "2025-07-12" {
		t.Errorf("wrong drivers: %+v", fun.Drivers)
	}
	if food := categoryOf(t, in, "food"); food.Status != StatusUsual || len(food.Drivers) != 0 {
		t.Errorf("food must be usual: %+v", food)
	}
}

func TestIncompleteMonthIsNotCompared(t *testing.T) {
	b := steadyYear()
	b.add("2026-01-02", "RENT", "home", -200000)
	b.closing("card", "2026-01-31")
	b.closing("bank", "2025-11-30", "2025-12-31") // No statement for January yet
	if in := b.insights(GranularityMonthly, ""); in.Period != "2025-12" {
		t.Errorf("default period is %s, want 2025-12", in.Period)
	}
	in := b.insights(GranularityMonthly, "2026-01")
	if in.Complete || in.Spend.Usual != nil || in.Spend.Cents != 200000 || len(in.Notices) != 0 {
		t.Errorf("an incomplete month must have a total but no comparison: %+v", in)
	}
	if len(in.Missing) != 1 || in.Missing[0] != (Coverage{"bank", "2025-12-31"}) {
		t.Errorf("missing coverage is %+v", in.Missing)
	}
}

func TestQuarterInProgressSaysWhichMonthIsMissing(t *testing.T) {
	b := steadyYear()
	for _, m := range []string{"2026-01", "2026-02"} {
		b.add(m+"-02", "RENT", "home", -200000)
		b.closing("card", monthStart(m).AddDate(0, 1, -1).Format(time.DateOnly))
	}
	b.closing("bank", "2025-11-30", "2025-12-31", "2026-01-31") // No statement for February yet
	in := b.insights(GranularityQuarterly, "")
	if in.Period != "2026-Q1" || in.Complete || !slices.Equal(in.Months, []string{"2026-01"}) {
		t.Fatalf("got %s with months %v", in.Period, in.Months)
	}
	if in.MissingMonth != "2026-02" || len(in.Missing) != 1 || in.Missing[0] != (Coverage{"bank", "2026-01-31"}) {
		t.Errorf("missing month is %q with %+v", in.MissingMonth, in.Missing)
	}
}

func TestClosedAccountDoesNotHoldBackAMonth(t *testing.T) {
	b := steadyYear()
	b.closing("old-card", "2025-01-31", "2025-02-28", "2025-03-31")
	if in := b.insights(GranularityMonthly, ""); in.Period != "2025-12" || !in.Complete {
		t.Errorf("got %s, complete %v", in.Period, in.Complete)
	}
}

func TestMissingStatementInTheMiddle(t *testing.T) {
	b := steadyYear()
	b.closing("bank", "2025-04-30", "2025-05-31", "2025-06-30", "2025-08-31", "2025-09-30", "2025-10-31", "2025-11-30", "2025-12-31")
	in := b.insights(GranularityMonthly, "2025-07")
	if in.Complete || len(in.Missing) != 1 || in.Missing[0].AccountSlug != "bank" {
		t.Errorf("July has no bank statement: %+v", in)
	}
	for _, p := range b.insights(GranularityMonthly, "2025-12").Periods {
		if p.Period == "2025-07" && p.InBasis {
			t.Error("an incomplete month must not define the usual range")
		}
	}
}

func TestYearInProgressUsesTheSameMonths(t *testing.T) {
	b := steadyYear()
	for _, m := range []string{"2026-01", "2026-02"} {
		b.add(m+"-02", "RENT", "home", -260000)
		b.closing("card", monthStart(m).AddDate(0, 1, -1).Format(time.DateOnly))
	}
	in := b.insights(GranularityYearly, "")
	if in.Period != "2026" || in.Complete || !slices.Equal(in.Months, []string{"2026-01", "2026-02"}) {
		t.Fatalf("got %s with months %v", in.Period, in.Months)
	}
	home := categoryOf(t, in, "home")
	if home.Cents != 520000 || home.Usual.TypicalCents != 410000 {
		t.Errorf("two months must be compared with two months of 2025: %+v %+v", home, home.Usual)
	}
	// One earlier year has no range, so a clear increase counts, and the chart also knows the same months.
	if home.Status != StatusHigher || home.DiffCents != 110000 {
		t.Errorf("the rent increase is not visible: %+v", home)
	}
	if before := in.Periods[0]; before.ComparedCents == 0 || before.ComparedCents >= before.SpendCents {
		t.Errorf("2025 needs the sum of the same two months: %+v", before)
	}
}

func TestNotices(t *testing.T) {
	b := steadyYear()
	for i := range b.txs {
		tx := &b.txs[i]
		if tx.MerchantKey == "PHONE" && tx.Date >= "2025-12" {
			tx.AmountCents = -6000 // higher price
		}
	}
	for _, m := range []string{"2025-10", "2025-11", "2025-12"} {
		b.add(m+"-20", "NEW TV", "fun", -1199) // third month in a row
	}
	for m := 5; m <= 11; m++ {
		b.add(fmt.Sprintf("2025-%02d-21", m), "GYM", "fun", -2499) // does not come in December
	}
	b.add("2025-12-03", "TICKETS", "fun", -8000)
	b.add("2025-12-03", "SNACKS", "fun", -500)
	b.add("2025-12-04", "TICKETS", "fun", -8000)
	in := b.insights(GranularityMonthly, "2025-12")
	want := []NoticeKind{NoticeDuplicate, NoticePriceChange, NoticeNewRepeating, NoticeStopped}
	if got := kindsOf(in); !slices.Equal(got, want) {
		t.Fatalf("one merchant must give one notice: got %v, want %v", got, want)
	}
	b.add("2025-12-28", "SOFA SHOP", "home", -40000)
	in = b.insights(GranularityMonthly, "2025-12")
	want = append(want, NoticeNewMerchant)
	if got := kindsOf(in); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v: %+v", got, want, in.Notices)
	}
	if n := in.Notices[1]; n.Merchant != "PHONE" || n.BeforeCents != 5000 || n.Cents != 6000 {
		t.Errorf("wrong price change: %+v", n)
	}
	if n := in.Notices[3]; n.Merchant != "GYM" || n.Date != "2025-11-21" {
		t.Errorf("wrong stopped bill: %+v", n)
	}

	// After a refund, the double charge is not a problem.
	b.add("2025-12-08", "TICKETS", "fun", 8000)
	if got := kindsOf(b.insights(GranularityMonthly, "2025-12")); slices.Contains(got, NoticeDuplicate) {
		t.Errorf("a refunded charge must not be a notice: %v", got)
	}
}

func TestIrregularPurchasesAreNotABill(t *testing.T) {
	b := steadyYear()
	for i, d := range []string{"04", "23", "11", "27", "08", "17"} {
		b.add(fmt.Sprintf("2025-%02d-%s", 6+i, d), "WAREHOUSE", "food", -int64(15000+1900*(i%3)))
	}
	in := b.insights(GranularityMonthly, "2025-12")
	if in.Repeating.Cents != 205000 || len(in.Notices) != 0 {
		t.Errorf("one shopping trip each month is not a bill: %+v %+v", in.Repeating, in.Notices)
	}
}

// Similar amounts in a few months are only chance if the days are far apart.
func TestSimilarAmountsOnOtherDaysAreNotABill(t *testing.T) {
	b := steadyYear()
	b.add("2025-10-20", "PHARMACY", "food", -3997)
	b.add("2025-11-28", "PHARMACY", "food", -3899)
	b.add("2025-12-11", "PHARMACY", "food", -3946)
	in := b.insights(GranularityMonthly, "2025-12")
	if in.Repeating.Cents != 205000 {
		t.Errorf("three visits to a pharmacy are not a bill: %+v", in.Bills)
	}
	var total int64
	for _, bill := range in.Bills {
		total += bill.Cents
	}
	if total != in.Repeating.Cents {
		t.Errorf("the bills add to %d, but repeating is %d", total, in.Repeating.Cents)
	}
}

func TestRentByCheckIsARepeatingBill(t *testing.T) {
	b := &book{}
	for m := 1; m <= 8; m++ {
		month := fmt.Sprintf("2025-%02d", m)
		b.add(month+"-03", fmt.Sprintf("CHECK #%d", 100+m), "home", -180000)
		b.closing("card", monthStart(month).AddDate(0, 1, -1).Format(time.DateOnly))
	}
	if in := b.insights(GranularityMonthly, "2025-08"); in.Repeating.Cents != 180000 {
		t.Errorf("repeating is %d, want 180000", in.Repeating.Cents)
	}
}

func TestLittleOrNoHistory(t *testing.T) {
	if in := ComputeInsights(nil, testCategories, nil, GranularityMonthly, ""); in.Period != "" || in.Categories == nil || in.Notices == nil {
		t.Errorf("no data must give empty lists: %+v", in)
	}
	in := steadyYear().insights(GranularityMonthly, "2025-02")
	if in.Spend.Usual != nil || in.Spend.Status != StatusUnknown || len(in.Categories) == 0 {
		t.Errorf("two months are not enough for a comparison: %+v", in)
	}
}
