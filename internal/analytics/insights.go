package analytics

import (
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"spendbox/internal/model"
)

// Insights compares one period with earlier periods of the same type, so that the Web UI can say
// what is normal, what is different, and what needs attention.
//
// Only complete months count. A month is complete when each active account has a statement for it.
type Insights struct {
	Granularity Granularity `json:"granularity"`
	Period      string      `json:"period"`
	Periods     []Point     `json:"periods"` // Oldest first
	Months      []string    `json:"months"`  // Months of the period that count in the figures
	Complete    bool        `json:"complete"`

	// The last month of the period that has transactions but is not complete, and the accounts that cause this.
	MissingMonth string     `json:"missing_month,omitempty"`
	Missing      []Coverage `json:"missing"`

	Spend     Figure `json:"spend"`
	Income    Figure `json:"income"`
	Kept      Figure `json:"kept"`
	Repeating Figure `json:"repeating"` // Bills that come each month, such as rent and subscriptions
	Flexible  Figure `json:"flexible"`  // All other spending

	ExternalInCents  int64 `json:"external_in_cents"`
	ExternalOutCents int64 `json:"external_out_cents"`
	UnlabeledCount   int   `json:"unlabeled_count"`
	UnlabeledCents   int64 `json:"unlabeled_cents"`

	Bills      []Bill           `json:"bills"`      // The bills in Repeating, largest first
	Categories []CategoryChange `json:"categories"` // Largest difference first
	Notices    []Notice         `json:"notices"`    // Most important first
}

// Point is one bar of the chart.
type Point struct {
	Period      string `json:"period"`
	SpendCents  int64  `json:"spend_cents"`
	IncomeCents int64  `json:"income_cents"`
	Complete    bool   `json:"complete"`
	InBasis     bool   `json:"in_basis"` // One of the earlier periods that define the usual range

	// Spending in the months that the comparison uses, if these are only a part of the period.
	ComparedCents int64 `json:"compared_cents,omitempty"`
}

// Usual is the range that includes most of the earlier periods, and the middle value.
type Usual struct {
	TypicalCents int64 `json:"typical_cents"`
	LowCents     int64 `json:"low_cents"`
	HighCents    int64 `json:"high_cents"`
}

// Status says how an amount compares with the usual range.
type Status string

const (
	StatusUnknown    Status = ""           // Too little history
	StatusUsual      Status = "usual"      // In the range, or the difference is small
	StatusHigher     Status = "higher"     // Above the range
	StatusLower      Status = "lower"      // Below the range
	StatusOccasional Status = "occasional" // In the range, but most periods have no such cost
)

// Figure is an amount with its usual range. Usual is nil if there is too little history.
type Figure struct {
	Cents  int64  `json:"cents"`
	Usual  *Usual `json:"usual,omitempty"`
	Status Status `json:"status"`
}

// CategoryChange compares the spending in one category with its usual range.
type CategoryChange struct {
	CategoryID string `json:"category_id"`
	Name       string `json:"name"`
	Figure
	DiffCents    int64    `json:"diff_cents"`
	TxCount      int      `json:"tx_count"`
	UsualTxCount int      `json:"usual_tx_count"`
	Drivers      []Driver `json:"drivers"` // Merchants that explain the difference
}

// Driver is a merchant that explains a part of the difference in a category.
type Driver struct {
	Merchant   string `json:"merchant"`
	Cents      int64  `json:"cents"`
	UsualCents int64  `json:"usual_cents"`
	LastBefore string `json:"last_before,omitempty"` // Last date before this period. Empty for a new merchant.
}

// NoticeKind names a pattern that needs attention.
type NoticeKind string

const (
	NoticeDuplicate    NoticeKind = "duplicate"     // Same merchant, account, and amount within one day
	NoticePriceChange  NoticeKind = "price_change"  // A repeating bill has a new amount
	NoticeNewRepeating NoticeKind = "new_repeating" // Third month in a row for a new merchant
	NoticeStopped      NoticeKind = "stopped"       // A repeating bill did not come
	NoticeNewMerchant  NoticeKind = "new_merchant"  // First purchase from this merchant, large amount
)

// Notice is one item for the user to look at.
type Notice struct {
	Kind        NoticeKind `json:"kind"`
	Merchant    string     `json:"merchant"`
	AccountSlug string     `json:"account_slug,omitempty"`
	Cents       int64      `json:"cents"`
	BeforeCents int64      `json:"before_cents,omitempty"`
	Date        string     `json:"date,omitempty"`
	OtherDate   string     `json:"other_date,omitempty"`
}

// Bill is a repeating bill with its total in the period.
type Bill struct {
	Merchant   string `json:"merchant"`
	CategoryID string `json:"category_id,omitempty"`
	Cents      int64  `json:"cents"`
}

// Coverage says up to which date an account has statements.
type Coverage struct {
	AccountSlug string `json:"account_slug"`
	CoveredTo   string `json:"covered_to"`
}

const (
	uncategorized = "uncategorized"

	// A statement can close a few days before the end of the month. Such a month still counts as complete.
	coverageSlackDays = 3
	// An account without a new statement for this long is probably closed, so it does not hold back a month.
	dormantAfterDays = 75
)

// How many earlier periods define "usual", and the smallest number that gives an answer.
var basisSize = map[Granularity]struct{ most, least int }{
	GranularityMonthly:   {12, 3},
	GranularityQuarterly: {6, 2},
	GranularityYearly:    {1, 1},
}

/* ---------- Months and periods ---------- */

func monthStart(month string) time.Time {
	t, _ := time.Parse("2006-01", month)
	return t
}

func addMonths(month string, n int) string {
	return monthStart(month).AddDate(0, n, 0).Format("2006-01")
}

func periodLength(g Granularity) int {
	switch g {
	case GranularityQuarterly:
		return 3
	case GranularityYearly:
		return 12
	default:
		return 1
	}
}

// firstMonthOf returns the first month of the period that contains the given month.
func firstMonthOf(month string, g Granularity) string {
	n := periodLength(g)
	return addMonths(month, -((int(monthStart(month).Month()) - 1) % n))
}

func day(date string) time.Time {
	t, _ := time.Parse(time.DateOnly, date)
	return t
}

func daysBetween(a, b time.Time) int {
	return int(math.Round(b.Sub(a).Hours() / 24))
}

/* ---------- Statistics ---------- */

// quantile interpolates between the sorted values. q is from 0 to 1.
func quantile(sorted []int64, q float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	at := q * float64(len(sorted)-1)
	lo := int(math.Floor(at))
	hi := min(lo+1, len(sorted)-1)
	return sorted[lo] + int64(math.Round((at-float64(lo))*float64(sorted[hi]-sorted[lo])))
}

func median(values []int64) int64 {
	s := slices.Clone(values)
	slices.Sort(s)
	return quantile(s, 0.5)
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// usualOf gives the middle value and the range that includes most values (from 10% to 90%).
// Two values do not show a range, so the function uses 10% around the middle value.
// One value, such as last year, has no range. Then each difference that is large enough counts.
func usualOf(values []int64) *Usual {
	if len(values) == 0 {
		return nil
	}
	s := slices.Clone(values)
	slices.Sort(s)
	u := &Usual{TypicalCents: quantile(s, 0.5), LowCents: quantile(s, 0.1), HighCents: quantile(s, 0.9)}
	if len(s) == 2 {
		margin := abs(u.TypicalCents) / 10
		u.LowCents, u.HighCents = u.TypicalCents-margin, u.TypicalCents+margin
	}
	return u
}

// newFigure compares cents with the earlier values. A difference below minDiff is never important.
func newFigure(cents int64, earlier []int64, minDiff int64) Figure {
	f := Figure{Cents: cents, Usual: usualOf(earlier)}
	if f.Usual == nil {
		return f
	}
	switch diff := cents - f.Usual.TypicalCents; {
	case abs(diff) < minDiff:
		f.Status = StatusUsual
	case cents > f.Usual.HighCents:
		f.Status = StatusHigher
	case cents < f.Usual.LowCents:
		f.Status = StatusLower
	case f.Usual.TypicalCents == 0 && cents > 0:
		f.Status = StatusOccasional
	default:
		f.Status = StatusUsual
	}
	return f
}

/* ---------- Coverage by statements ---------- */

// coverage finds the months that each active account covers with statements.
type coverage struct {
	missing map[string][][2]time.Time // account -> date ranges without a statement
	covered map[string]time.Time      // account -> last closing date
	start   time.Time                 // first day that a statement covers
}

func newCoverage(statements []*model.Statement) coverage {
	c := coverage{missing: map[string][][2]time.Time{}, covered: map[string]time.Time{}}
	closings := map[string][]time.Time{}
	var newest time.Time
	for _, st := range statements {
		t, err := time.Parse(time.DateOnly, st.ClosingDate)
		if err != nil {
			continue
		}
		closings[st.AccountSlug] = append(closings[st.AccountSlug], t)
		if t.After(newest) {
			newest = t
		}
		if from := t.AddDate(0, 0, -31); c.start.IsZero() || from.Before(c.start) {
			c.start = from
		}
	}
	for account, dates := range closings {
		sort.Slice(dates, func(i, j int) bool { return dates[i].Before(dates[j]) })
		var steps []int64
		for i := 1; i < len(dates); i++ {
			steps = append(steps, int64(daysBetween(dates[i-1], dates[i])))
		}
		normal := median(steps)
		for i, step := range steps {
			if len(steps) >= 2 && step > 45 && float64(step) > 1.6*float64(normal) {
				c.missing[account] = append(c.missing[account], [2]time.Time{dates[i].AddDate(0, 0, 1), dates[i+1].AddDate(0, 0, -int(normal))})
			}
		}
		last := dates[len(dates)-1]
		c.covered[account] = last
		if daysBetween(last, newest) <= dormantAfterDays {
			c.missing[account] = append(c.missing[account], [2]time.Time{last.AddDate(0, 0, 1), last.AddDate(100, 0, 0)})
		}
	}
	return c
}

// lacking returns the accounts that do not cover the month.
func (c coverage) lacking(month string) []Coverage {
	first := monthStart(month)
	last := first.AddDate(0, 1, -1)
	out := []Coverage{}
	for account, ranges := range c.missing {
		for _, r := range ranges {
			from, to := r[0], r[1]
			if from.Before(first) {
				from = first
			}
			if to.After(last) {
				to = last
			}
			if daysBetween(from, to)+1 > coverageSlackDays {
				out = append(out, Coverage{AccountSlug: account, CoveredTo: r[0].AddDate(0, 0, -1).Format(time.DateOnly)})
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AccountSlug < out[j].AccountSlug })
	return out
}

func (c coverage) complete(month string) bool {
	return daysBetween(monthStart(month), c.start) <= coverageSlackDays && len(c.lacking(month)) == 0
}

/* ---------- Ledger ---------- */

type charge struct {
	date    string
	cents   int64 // Positive for money out
	account string
}

type seriesKey struct{ category, merchant string }

// ledger holds the monthly sums that all comparisons use.
type ledger struct {
	spend, income, extIn, extOut map[string]int64 // by month
	category                     map[string]map[string]int64
	categoryCount                map[string]map[string]int64
	merchant                     map[seriesKey]map[string]int64
	charges                      map[string][]charge // merchant -> purchases, oldest first
	refunds                      map[string][]charge
	unlabeledCount               map[string]int64
	categoryOf                   map[string]string // merchant -> category of its newest purchase
	months                       []string          // all months with transactions, oldest first
}

func addTo[K comparable](m map[K]map[string]int64, key K, month string, n int64) {
	if m[key] == nil {
		m[key] = map[string]int64{}
	}
	m[key][month] += n
}

// merchantOf names the merchant. Each check has its own number, so checks with one amount are one payee.
func merchantOf(tx model.Transaction) string {
	if model.IsCheckMerchant(tx.MerchantKey) {
		return "CHECK " + centsText(-tx.AmountCents)
	}
	if tx.MerchantKey != "" {
		return tx.MerchantKey
	}
	return tx.Description
}

func isCheckGroup(merchant string) bool { return strings.HasPrefix(merchant, "CHECK $") }

func centsText(cents int64) string {
	digits := []byte{}
	n := abs(cents)
	for i := 0; n > 0 || i < 3; i++ {
		if i == 2 {
			digits = append(digits, '.')
		}
		digits = append(digits, byte('0'+n%10))
		n /= 10
	}
	slices.Reverse(digits)
	return "$" + string(digits)
}

func newLedger(txs []model.Transaction, categories []model.Category) *ledger {
	kinds := map[string]model.CategoryKind{}
	for _, c := range categories {
		kinds[c.ID] = c.Kind
	}
	l := &ledger{
		spend: map[string]int64{}, income: map[string]int64{}, extIn: map[string]int64{}, extOut: map[string]int64{},
		category: map[string]map[string]int64{}, categoryCount: map[string]map[string]int64{}, merchant: map[seriesKey]map[string]int64{},
		charges: map[string][]charge{}, refunds: map[string][]charge{}, unlabeledCount: map[string]int64{}, categoryOf: map[string]string{},
	}
	seen := map[string]bool{}
	newest := map[string]string{}
	for _, tx := range txs {
		if len(tx.Date) < 7 {
			continue
		}
		month := tx.Date[:7]
		if !seen[month] {
			seen[month] = true
			l.months = append(l.months, month)
		}
		kind, labeled := kinds[tx.CategoryID]
		switch {
		case labeled && kind == model.KindTransfer:
			if tx.TransferPairID == "" {
				if tx.AmountCents < 0 {
					l.extOut[month] -= tx.AmountCents
				} else {
					l.extIn[month] += tx.AmountCents
				}
			}
			continue
		case labeled && kind == model.KindIncome:
			l.income[month] += tx.AmountCents
			continue
		}
		id := tx.CategoryID
		if !labeled {
			id = uncategorized
			l.unlabeledCount[month]++
		}
		name := merchantOf(tx)
		if tx.Date >= newest[name] {
			newest[name], l.categoryOf[name] = tx.Date, tx.CategoryID
		}
		l.spend[month] -= tx.AmountCents
		addTo(l.category, id, month, -tx.AmountCents)
		addTo(l.categoryCount, id, month, 1)
		addTo(l.merchant, seriesKey{id, name}, month, -tx.AmountCents)
		if tx.AmountCents < 0 {
			l.charges[name] = append(l.charges[name], charge{tx.Date, -tx.AmountCents, tx.AccountSlug})
		} else {
			l.refunds[name] = append(l.refunds[name], charge{tx.Date, tx.AmountCents, tx.AccountSlug})
		}
	}
	sort.Strings(l.months)
	for _, list := range l.charges {
		sort.SliceStable(list, func(i, j int) bool { return list[i].date < list[j].date })
	}
	return l
}

func sumOf(series map[string]int64, months []string) (total int64) {
	for _, m := range months {
		total += series[m]
	}
	return total
}

func valuesOf(series map[string]int64, basis [][]string) []int64 {
	out := make([]int64, 0, len(basis))
	for _, months := range basis {
		out = append(out, sumOf(series, months))
	}
	return out
}

/* ---------- Repeating bills ---------- */

// mostly reports whether at least three quarters of the values are near the middle value.
func mostly(values []int64, near func(v, mid int64) bool) bool {
	mid := median(values)
	n := 0
	for _, v := range values {
		if near(v, mid) {
			n++
		}
	}
	return n*4 >= len(values)*3
}

// repeatingMonths returns the months in which a merchant sent a bill that comes each month.
// A bill comes about one time each month, with the same amount or on about the same day.
func repeatingMonths(list []charge, months []string) map[string]bool {
	byMonth := map[string][]charge{}
	for _, c := range list {
		byMonth[c.date[:7]] = append(byMonth[c.date[:7]], c)
	}
	out := map[string]bool{}
	year := min(12, len(months))
	check := func(window []string, least int) {
		var amounts, days []int64
		active, crowded := 0, 0
		for _, m := range window {
			if n := len(byMonth[m]); n > 0 {
				active++
				if n > 1 {
					crowded++
				}
			}
			for _, c := range byMonth[m] {
				amounts = append(amounts, c.cents)
				days = append(days, int64(day(c.date).Day()))
			}
		}
		if active < least || crowded > len(window)/6 {
			return
		}
		amountIn := func(pct int64) bool {
			return mostly(amounts, func(v, mid int64) bool { return abs(v-mid)*100 <= mid*pct })
		}
		dayIn := func(n int64) bool {
			return mostly(days, func(v, mid int64) bool { return min(abs(v-mid), 31-abs(v-mid)) <= n })
		}
		// The same amount, or almost the same amount on about the same day.
		bill := amountIn(0) || (amountIn(5) && dayIn(5))
		if len(window) >= 6 {
			bill = bill || amountIn(5) || (amountIn(15) && dayIn(3))
		}
		// A bill can also change, such as electricity. Then the day must agree for much longer,
		// because a few shopping trips on about the same day are only chance.
		if len(window) >= max(6, year) {
			bill = bill || dayIn(2)
		}
		if bill {
			for _, m := range window {
				if len(byMonth[m]) > 0 {
					out[m] = true
				}
			}
		}
	}
	for i := range months {
		if year > 6 && i+year <= len(months) {
			check(months[i:i+year], year*5/6)
		}
		if i+6 <= len(months) {
			check(months[i:i+6], 5)
		}
		if i+3 <= len(months) {
			check(months[i:i+3], 3)
		}
	}
	return out
}

/* ---------- Insights ---------- */

// ComputeInsights compares the selected period with earlier periods.
// An empty or unknown period selects the one that contains the latest complete month.
func ComputeInsights(txs []model.Transaction, categories []model.Category, statements []*model.Statement, g Granularity, period string) Insights {
	if _, ok := basisSize[g]; !ok {
		g = GranularityMonthly
	}
	res := Insights{Granularity: g, Periods: []Point{}, Months: []string{}, Missing: []Coverage{}, Bills: []Bill{}, Categories: []CategoryChange{}, Notices: []Notice{}}
	l := newLedger(txs, categories)
	if len(l.months) == 0 {
		return res
	}
	cov := newCoverage(statements)
	complete := map[string]bool{}
	var completeMonths []string
	for m := l.months[0]; m <= l.months[len(l.months)-1]; m = addMonths(m, 1) {
		if cov.complete(m) {
			complete[m] = true
			completeMonths = append(completeMonths, m)
		}
	}
	keyOf := func(month string) string { return PeriodKey(month, g) }

	// Find the periods and the month in which each one starts.
	starts := map[string]string{}
	var order []string
	for _, m := range l.months {
		if k := keyOf(m); starts[k] == "" {
			starts[k] = firstMonthOf(m, g)
			order = append(order, k)
		}
	}
	if starts[period] == "" {
		period = order[len(order)-1]
		if n := len(completeMonths); n > 0 {
			period = keyOf(completeMonths[n-1])
		}
	}
	res.Period = period

	// counted returns the complete months of a period, or all months if none is complete.
	length := periodLength(g)
	counted := func(first string) (months []string, any bool) {
		var all []string
		for i := range length {
			m := addMonths(first, i)
			all = append(all, m)
			if complete[m] {
				months = append(months, m)
			}
		}
		if len(months) == 0 {
			return all, false
		}
		return months, true
	}
	months, comparable := counted(starts[period])
	res.Complete = comparable && len(months) == length
	for _, m := range months {
		if comparable || slices.Contains(l.months, m) {
			res.Months = append(res.Months, m)
		}
	}
	for i := length - 1; i >= 0 && !res.Complete; i-- {
		if m := addMonths(starts[period], i); !complete[m] && slices.Contains(l.months, m) {
			res.MissingMonth, res.Missing = m, cov.lacking(m)
			break
		}
	}

	// Compare with the same months of earlier periods, so that a year in progress is compared fairly.
	var basis [][]string
	inBasis := map[string]bool{}
	size := basisSize[g]
	if comparable {
		for back := 1; back <= size.most; back++ {
			var same []string
			for _, m := range months {
				if e := addMonths(m, -back*length); complete[e] {
					same = append(same, e)
				}
			}
			if len(same) == len(months) {
				basis = append(basis, same)
				inBasis[keyOf(same[0])] = true
			}
		}
		if len(basis) < size.least {
			basis, inBasis = nil, map[string]bool{}
		}
	}

	for _, k := range order {
		ms, ok := counted(starts[k])
		res.Periods = append(res.Periods, Point{
			Period: k, SpendCents: sumOf(l.spend, ms), IncomeCents: sumOf(l.income, ms),
			Complete: ok && len(ms) == length, InBasis: inBasis[k],
		})
	}
	// A period in progress is compared with a part of each earlier period.
	for _, same := range basis {
		if len(same) == length {
			break
		}
		at := slices.Index(order, keyOf(same[0]))
		res.Periods[at].ComparedCents = sumOf(l.spend, same)
	}

	// Totals
	figure := func(series map[string]int64) Figure {
		earlier := valuesOf(series, basis)
		return newFigure(sumOf(series, months), earlier, max(5000, abs(median(earlier))*3/100))
	}
	res.Spend = figure(l.spend)
	res.Income = figure(l.income)
	kept := map[string]int64{}
	for _, m := range l.months {
		kept[m] = l.income[m] - l.spend[m]
	}
	res.Kept = figure(kept)

	repeating, flexible := map[string]int64{}, map[string]int64{}
	bills := map[string]map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(l.charges)) {
		list := l.charges[name]
		var inPeriod int64
		bills[name] = repeatingMonths(list, completeMonths)
		for _, c := range list {
			if m := c.date[:7]; bills[name][m] {
				repeating[m] += c.cents
				if slices.Contains(months, m) {
					inPeriod += c.cents
				}
			}
		}
		if inPeriod > 0 {
			res.Bills = append(res.Bills, Bill{name, l.categoryOf[name], inPeriod})
		}
	}
	sort.SliceStable(res.Bills, func(i, j int) bool { return res.Bills[i].Cents > res.Bills[j].Cents })
	for _, m := range l.months {
		flexible[m] = l.spend[m] - repeating[m]
	}
	res.Repeating = figure(repeating)
	res.Flexible = figure(flexible)

	res.ExternalInCents, res.ExternalOutCents = sumOf(l.extIn, months), sumOf(l.extOut, months)
	res.UnlabeledCount = int(sumOf(l.unlabeledCount, months))
	res.UnlabeledCents = sumOf(l.category[uncategorized], months)

	res.Categories = categoryChanges(l, categories, months, basis, res.Spend)
	if comparable {
		res.Notices = findNotices(l, bills, months, completeMonths, res.Spend)
	}
	return res
}

func categoryChanges(l *ledger, categories []model.Category, months []string, basis [][]string, spend Figure) []CategoryChange {
	names := map[string]string{uncategorized: "No category"}
	for _, c := range categories {
		names[c.ID] = c.Name
	}
	// A smaller difference does not deserve attention.
	minDiff := int64(2500)
	if spend.Usual != nil {
		minDiff = max(minDiff, spend.Usual.TypicalCents*15/1000)
	}
	out := []CategoryChange{}
	for id, series := range l.category {
		c := CategoryChange{
			CategoryID: id, Name: names[id], Drivers: []Driver{},
			Figure:       newFigure(sumOf(series, months), valuesOf(series, basis), minDiff),
			TxCount:      int(sumOf(l.categoryCount[id], months)),
			UsualTxCount: int(median(valuesOf(l.categoryCount[id], basis))),
		}
		if c.TxCount == 0 && (c.Usual == nil || c.Usual.TypicalCents == 0) {
			continue
		}
		if c.Usual != nil {
			c.DiffCents = c.Cents - c.Usual.TypicalCents
		}
		if c.Status != StatusUsual && c.Status != StatusUnknown {
			c.Drivers = findDrivers(l, id, months, basis, c.DiffCents)
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if abs(a.DiffCents) != abs(b.DiffCents) {
			return abs(a.DiffCents) > abs(b.DiffCents)
		}
		if a.Cents != b.Cents {
			return a.Cents > b.Cents
		}
		return a.Name < b.Name
	})
	return out
}

// findDrivers returns at most two merchants that moved in the same direction as the category.
func findDrivers(l *ledger, category string, months []string, basis [][]string, diff int64) []Driver {
	type candidate struct {
		Driver
		move int64
	}
	sign := int64(1)
	if diff < 0 {
		sign = -1
	}
	var list []candidate
	for key, series := range l.merchant {
		if key.category != category {
			continue
		}
		d := Driver{Merchant: key.merchant, Cents: sumOf(series, months), UsualCents: median(valuesOf(series, basis))}
		move := (d.Cents - d.UsualCents) * sign
		if move < max(500, abs(diff)/5) {
			continue
		}
		for _, c := range l.charges[key.merchant] {
			if c.date[:7] < months[0] {
				d.LastBefore = c.date
			}
		}
		list = append(list, candidate{d, move})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].move != list[j].move {
			return list[i].move > list[j].move
		}
		return list[i].Merchant < list[j].Merchant
	})
	out := []Driver{}
	for _, c := range list[:min(2, len(list))] {
		out = append(out, c.Driver)
	}
	return out
}

/* ---------- Notices ---------- */

func findNotices(l *ledger, bills map[string]map[string]bool, months, completeMonths []string, spend Figure) []Notice {
	inPeriod := func(date string) bool { return slices.Contains(months, date[:7]) }
	at := slices.Index(completeMonths, months[0]) // Complete months before this period
	last := months[len(months)-1]
	end := slices.Index(completeMonths, last)
	large := int64(7500)
	if spend.Usual != nil {
		large = max(large, spend.Usual.TypicalCents/50)
	}

	byKind := map[NoticeKind][]Notice{}
	add := func(n Notice) { byKind[n.Kind] = append(byKind[n.Kind], n) }

	for name, list := range l.charges {
		// The same charge two times. Skip it if a refund came, or if this merchant often charges like this.
		var pairs []Notice
		earlierPairs := 0
		for i := 1; i < len(list) && !isCheckGroup(name); i++ {
			b := list[i]
			for k := i - 1; k >= 0 && daysBetween(day(list[k].date), day(b.date)) <= 1; k-- {
				a := list[k]
				if a.cents != b.cents || a.account != b.account || a.cents < 1000 {
					continue
				}
				refunded := slices.ContainsFunc(l.refunds[name], func(r charge) bool { return r.cents == b.cents && r.date >= b.date })
				if inPeriod(b.date) && !refunded {
					pairs = append(pairs, Notice{Kind: NoticeDuplicate, Merchant: name, AccountSlug: b.account, Cents: b.cents, Date: a.date, OtherDate: b.date})
				} else if b.date[:7] < months[0] {
					earlierPairs++
				}
				break
			}
		}
		if earlierPairs < 2 {
			byKind[NoticeDuplicate] = append(byKind[NoticeDuplicate], pairs...)
		}

		first := list[0].date[:7]
		firstAt := slices.Index(completeMonths, first)

		// A steady bill with a new amount. Several changes in one period become one notice.
		var price *Notice
		for i := 3; i < len(list); i++ {
			c, before := list[i], list[i-1].cents
			steady := abs(list[i-2].cents-before)*100 <= before && abs(list[i-3].cents-before)*100 <= before
			change := abs(c.cents - before)
			if !inPeriod(c.date) || !bills[name][c.date[:7]] || !steady || change < 50 || change*100 < before*3 {
				continue
			}
			if price == nil {
				price = &Notice{Kind: NoticePriceChange, Merchant: name, BeforeCents: before}
			}
			price.Cents, price.Date = c.cents, c.date
		}
		if price != nil && price.Cents != price.BeforeCents {
			add(*price)
		}

		// The third month in a row for a merchant that is new.
		isNewBill := false
		if firstAt >= 3 && firstAt+2 < len(completeMonths) {
			third := completeMonths[firstAt+2]
			if slices.Contains(months, third) && bills[name][first] && bills[name][third] {
				isNewBill = true
				add(Notice{Kind: NoticeNewRepeating, Merchant: name, Cents: list[len(list)-1].cents, Date: list[0].date})
			}
		}

		// A bill that came in each of the four months before, but not in the last month.
		if end >= 4 {
			came := true
			for _, m := range completeMonths[end-4 : end] {
				came = came && bills[name][m]
			}
			// A bill can move by a few days into the month before or after, so look around the expected day.
			var days []int64
			before := list[0]
			for _, c := range list {
				days = append(days, int64(day(c.date).Day()))
				if c.date[:7] < last {
					before = c
				}
			}
			start := monthStart(last)
			expected := start.AddDate(0, 0, min(int(median(days)), start.AddDate(0, 1, -1).Day())-1)
			for _, c := range list {
				if d := daysBetween(day(c.date), expected); c.date[:7] == last || (d >= -8 && d <= 8) {
					came = false
				}
			}
			if came {
				add(Notice{Kind: NoticeStopped, Merchant: name, BeforeCents: before.cents, Date: before.date})
			}
		}

		// A large first purchase.
		if at >= 3 && first >= months[0] && inPeriod(list[0].date) && !isNewBill && !isCheckGroup(name) {
			total := int64(0)
			for _, c := range list {
				if inPeriod(c.date) {
					total += c.cents
				}
			}
			if total >= large {
				add(Notice{Kind: NoticeNewMerchant, Merchant: name, Cents: total, Date: list[0].date})
			}
		}
	}

	out := []Notice{}
	for _, kind := range []NoticeKind{NoticeDuplicate, NoticePriceChange, NoticeNewRepeating, NoticeStopped, NoticeNewMerchant} {
		list := byKind[kind]
		sort.Slice(list, func(i, j int) bool {
			a, b := abs(list[i].Cents-list[i].BeforeCents), abs(list[j].Cents-list[j].BeforeCents)
			if a != b {
				return a > b
			}
			return list[i].Merchant+list[i].Date < list[j].Merchant+list[j].Date
		})
		added := 0
		for _, n := range list {
			// One notice is enough for a merchant, and two new merchants are enough for a period.
			repeated := slices.ContainsFunc(out, func(o Notice) bool { return o.Merchant == n.Merchant && o.Kind != n.Kind })
			if repeated || (kind == NoticeNewMerchant && added == 2) {
				continue
			}
			out = append(out, n)
			added++
		}
	}
	return out
}
