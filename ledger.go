package main

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const ledgerRange = "'combined data'!A:Q"
const snapshotRange = "'snapshot'!A:Z"
const dublin = "Europe/Dublin"
const monthLayout = "2006-01"

var monthPattern = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)
var ledgerFields = map[string]string{
	"Transaction ID": "transaction_id", "Date": "date", "Month": "month", "Account": "account",
	"Description": "description", "Merchant": "merchant", "Amount EUR": "amount_eur", "Fee EUR": "fee_eur",
	"Type": "type", "Category": "category", "Spending class": "spending_class", "Source references": "source_references",
	"Review status": "review_status", "Notes": "notes", "Balance EUR": "balance_eur",
	"Include provisional totals": "include_provisional_totals", "Receipt group ID": "receipt_group_id",
}

func cell(row []any, index int) any {
	if index >= 0 && index < len(row) {
		return row[index]
	}
	return nil
}

func cellText(value any) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}

func sheetDate(value any) string {
	if serial, ok := number(value); ok {
		if serial >= 1 && serial < 80001 {
			epoch := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
			return epoch.AddDate(0, 0, int(serial)).Format(dateLayout)
		}
		return ""
	}
	if date, err := parseDate(cellText(value)); err == nil {
		return date.Format(dateLayout)
	}
	return ""
}

func exactDecimal(value any) (decimal.Decimal, bool) {
	text := cellText(value)
	if len(text) > 160 {
		return decimal.Zero, false
	}
	result, err := decimal.NewFromString(text)
	if err != nil || result.Exponent() < -100 || result.Exponent() > 100 {
		return decimal.Zero, false
	}
	return result, true
}

func sheetMoney(value any) (decimal.Decimal, bool) {
	if text, ok := value.(string); ok {
		value = strings.NewReplacer("€", "", ",", "", " ", "").Replace(strings.TrimSpace(text))
	}
	return exactDecimal(value)
}

func money(value decimal.Decimal) string { return value.StringFixedBank(2) }

func decimalValue(value any) decimal.Decimal {
	result, _ := exactDecimal(value)
	return result
}

func parseLedger(values [][]any) (rows []object, warnings, problems []string) {
	rows, warnings, problems = []object{}, []string{}, []string{}
	if len(values) == 0 || !slices.ContainsFunc(values[0], func(value any) bool { return cellText(value) != "" }) {
		return rows, warnings, []string{"The 'combined data' tab has no header row"}
	}
	header := values[0]
	columns := make(map[string]int)
	var unknown []string
	for index, raw := range header {
		text := cellText(raw)
		if field := ledgerFields[text]; field != "" {
			columns[field] = index
		} else if text != "" {
			unknown = append(unknown, text)
		}
	}
	if len(unknown) > 0 {
		warnings = append(warnings, "Ignoring unknown columns: "+strings.Join(unknown, ", "))
	}
	var missing []string
	for _, name := range []string{"Amount EUR", "Date", "Include provisional totals", "Transaction ID", "Type"} {
		if _, ok := columns[ledgerFields[name]]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return rows, warnings, []string{"Missing required columns: " + strings.Join(missing, ", ")}
	}
	if len(values)-1 > 50000 {
		return rows, warnings, []string{"Ledger exceeds the 50000 row limit"}
	}
	for i, raw := range values[1:] {
		row := object{"row": i + 2}
		original := object{}
		for _, field := range ledgerFields {
			var value any
			if column, ok := columns[field]; ok {
				value = cell(raw, column)
			}
			original[field] = value
			switch field {
			case "date":
				row[field] = nullable(sheetDate(value))
			case "amount_eur", "fee_eur", "balance_eur":
				row[field] = nil
				if amount, ok := sheetMoney(value); ok {
					row[field] = amount.StringFixed(max(0, -amount.Exponent()))
				}
			case "month":
				row[field] = nil
				if month := cellText(value); monthPattern.MatchString(month) {
					row[field] = month
				}
			case "include_provisional_totals":
				row[field] = nil
				if flag := strings.ToUpper(cellText(value)); flag == "YES" || flag == "NO" {
					row[field] = flag
				}
			default:
				row[field] = nullable(cellText(value))
			}
		}
		warn := func(message string) { warnings = append(warnings, fmt.Sprintf("row %d: %s", i+2, message)) }
		if row["transaction_id"] == nil {
			warn("missing Transaction ID; kept but flagged")
		}
		if row["date"] == nil && cellText(original["date"]) != "" {
			warn(fmt.Sprintf("unparseable Date %s; stored as null", quotedCell(original["date"])))
		}
		if row["month"] == nil && cellText(original["month"]) != "" {
			warn("Month must be YYYY-MM; stored as null")
		} else if day, month := str(row["date"]), str(row["month"]); day != "" && month != "" && day[:7] != month {
			warn(fmt.Sprintf("Month %s does not match Date %s", month, day))
		}
		if row["amount_eur"] == nil && cellText(original["amount_eur"]) != "" {
			warn(fmt.Sprintf("unparseable Amount EUR %s; stored as null", quotedCell(original["amount_eur"])))
		}
		if row["include_provisional_totals"] == nil && cellText(original["include_provisional_totals"]) != "" {
			warn("Include provisional totals must be YES or NO; stored as null")
		}
		rows = append(rows, row)
	}
	return rows, warnings, problems
}

func quotedCell(value any) string {
	if text, ok := value.(string); ok {
		return "'" + strings.ReplaceAll(text, "'", "\\'") + "'"
	}
	return cellText(value)
}

func ledgerMonths(rows []object) []string {
	months := make(map[string]bool)
	for _, row := range rows {
		if month := str(row["month"]); monthPattern.MatchString(month) {
			months[month] = true
		}
	}
	return slices.Sorted(maps.Keys(months))
}

func ledgerCoverage(rows []object, cutoff string) object {
	months := ledgerMonths(rows)
	coverage := object{
		"row_count": len(rows), "months": months, "first_month": nil, "last_month": nil,
		"cutoff": cutoff, "timezone": dublin, "currency": "EUR",
	}
	if len(months) != 0 {
		coverage["first_month"], coverage["last_month"] = months[0], months[len(months)-1]
	}
	return coverage
}

type period struct{ start, end string }

func (p period) public() object { return object{"start": nullable(p.start), "end": nullable(p.end)} }

func resolvePeriod(preset, start, end *string, now time.Time) (period, error) {
	if preset == nil && start == nil && end == nil {
		value := "this_month"
		preset = &value
	}
	if preset != nil {
		offsets := map[string]int{"this_month": 0, "last_month": -1, "last_3": -2, "last_6": -5, "last_12": -11}
		offset, known := offsets[*preset]
		if !known && *preset != "all" && *preset != "ytd" {
			return period{}, fail(400, "period must be one of this_month, last_month, last_3, last_6, last_12, ytd, all or start/end months")
		}
		if start != nil || end != nil {
			return period{}, fail(400, "use either a period preset or start/end, not both")
		}
		today := habitDay(now, dublin)
		first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
		switch *preset {
		case "all":
			return period{}, nil
		case "last_month":
			prior := first.AddDate(0, -1, 0).Format(monthLayout)
			return period{prior, prior}, nil
		case "ytd":
			return period{fmt.Sprintf("%04d-01", first.Year()), first.Format(monthLayout)}, nil
		default:
			return period{first.AddDate(0, offset, 0).Format(monthLayout), first.Format(monthLayout)}, nil
		}
	}
	if start == nil || end == nil {
		return period{}, fail(400, "supply both start and end months (YYYY-MM)")
	}
	if !monthPattern.MatchString(*start) || !monthPattern.MatchString(*end) || strings.HasPrefix(*start, "0000") || strings.HasPrefix(*end, "0000") {
		return period{}, fail(400, "start and end must be whole months in YYYY-MM format")
	}
	if *start > *end {
		return period{}, fail(400, "start must not be after end")
	}
	return period{*start, *end}, nil
}

func (p period) months() []string {
	months := []string{}
	if p.start == "" {
		return months
	}
	first, _ := time.Parse(monthLayout, p.start)
	for month := first; month.Year() <= 9999 && month.Format(monthLayout) <= p.end; month = month.AddDate(0, 1, 0) {
		months = append(months, month.Format(monthLayout))
	}
	return months
}

func (p period) contains(row object) bool {
	month := str(row["month"])
	return p.start == "" || (month >= p.start && month <= p.end)
}

var budgetType = map[string]string{"Income": "income", "Expense": "spending", "Refund": "refunds"}

func ledgerRows(rows []object) []object {
	counts := make(map[string]int)
	for _, row := range rows {
		counts[str(row["transaction_id"])]++
	}
	result := make([]object, 0, len(rows))
	for _, raw := range rows {
		kind, month, day := str(raw["type"]), str(raw["month"]), str(raw["date"])
		id, included := str(raw["transaction_id"]), str(raw["include_provisional_totals"])
		value, ok := exactDecimal(raw["amount_eur"])
		warnings := []string{}
		if !ok || !value.Equal(value.RoundBank(2)) {
			value = decimal.Zero
			warnings = append(warnings, "invalid_amount")
		}
		switch {
		case id == "":
			warnings = append(warnings, "missing_transaction_id")
		case counts[id] > 1:
			warnings = append(warnings, "duplicate_transaction_id")
		}
		if !monthPattern.MatchString(month) {
			warnings = append(warnings, "invalid_month")
		}
		if budgetType[kind] == "" && kind != "Transfer" {
			warnings = append(warnings, "invalid_type")
		}
		if included != "YES" && included != "NO" {
			warnings = append(warnings, "invalid_inclusion_flag")
		}
		if included == "YES" && budgetType[kind] != "" && str(raw["category"]) == "" {
			warnings = append(warnings, "missing_category")
		}
		if (kind == "Expense" && value.IsPositive()) || ((kind == "Income" || kind == "Refund") && value.IsNegative()) {
			warnings = append(warnings, "invalid_amount_sign")
		}
		if day != "" && month != "" && !strings.HasPrefix(day, month) {
			warnings = append(warnings, "date_month_mismatch")
		}
		reason := ""
		switch {
		case len(warnings) > 0:
			reason = warnings[0]
		case kind == "Transfer":
			reason = "transfer_not_budget"
		case included != "YES":
			reason = "sheet_inclusion_not_yes"
		}
		if kind == "Transfer" && included == "YES" {
			warnings = append(warnings, "transfer_inclusion_conflict")
		}
		if day == "" && reason == "" {
			warnings = append(warnings, "missing_exact_date")
		}
		if reason != "" {
			value = decimal.Zero
		}
		row := maps.Clone(raw)
		row["derived"] = object{
			"source": "ledger", "type": raw["type"], "category": raw["category"], "excluded": reason != "",
			"exclusion_reason": nullable(reason), "review": len(warnings) != 0, "warnings": warnings,
			"applied_rules": []object{}, "rule_id": nil, "action": nil, "action_value": "",
			"effective_budget_amount_eur": money(value), "investment_amount_eur": "0.00", "transfer_amount_eur": "0.00",
		}
		result = append(result, row)
	}
	return result
}

func ledgerTotals(rows []object) object {
	sum := map[string]decimal.Decimal{}
	count := 0
	for _, row := range rows {
		data := obj(row["derived"])
		if key := budgetType[str(data["type"])]; key != "" && !flag(data["excluded"]) {
			sum[key] = sum[key].Add(decimalValue(data["effective_budget_amount_eur"]))
			count++
		}
	}
	return object{"income": money(sum["income"]), "spending": money(sum["spending"]), "refunds": money(sum["refunds"]),
		"transfers": "0.00", "investment": "0.00", "rows": count, "net": money(sum["income"].Add(sum["spending"]).Add(sum["refunds"]))}
}

func ledgerBudget(rows []object, months period) object {
	scope := []object{}
	review, invalid := 0, 0
	for _, row := range rows {
		if !months.contains(row) {
			continue
		}
		scope = append(scope, row)
		derived := obj(row["derived"])
		if flag(derived["review"]) {
			review++
			if flag(derived["excluded"]) {
				invalid++
			}
		}
	}
	available := ledgerMonths(rows)
	gaps := slices.DeleteFunc(months.months(), func(month string) bool {
		_, found := slices.BinarySearch(available, month)
		return found
	})
	totals := ledgerTotals(scope)
	return object{
		"period": months.public(), "sheet_totals": totals, "adjusted_totals": totals,
		"reconciliation_bridge": object{"income": "0.00", "spending": "0.00", "refunds": "0.00", "net": "0.00"},
		"receipt_conflicts":     []string{}, "gaps": gaps, "available_months": available, "provisional": review > 0,
		"currency": "EUR", "review_count": review, "excluded_invalid_count": invalid,
	}
}

func ledgerSinkingStatus() object {
	return object{"available": false, "provisional": true,
		"reason": "Sinking fund balances require reconciled account balances; budget recognition is recorded in the ledger."}
}

func budgetRows(rows []object, months period) []object {
	result := []object{}
	for _, row := range rows {
		derived := obj(row["derived"])
		if months.contains(row) && !flag(derived["excluded"]) && budgetType[str(derived["type"])] != "" {
			result = append(result, row)
		}
	}
	return result
}

func ledgerCashflow(rows []object, months period, by string) []object {
	groups := make(map[string][]object)
	for _, row := range budgetRows(rows, months) {
		groups[str(row["month"])] = append(groups[str(row["month"])], row)
	}
	result := []object{}
	for _, month := range slices.Sorted(maps.Keys(groups)) {
		rows := groups[month]
		item := object{"month": month}
		switch by {
		case "month":
			item["net"] = ledgerTotals(rows)["net"]
		case "trends":
			totals := ledgerTotals(rows)
			for _, name := range []string{"income", "spending", "refunds", "net"} {
				item[name] = totals[name]
			}
		case "category", "breakdown":
			totals := make(map[string]decimal.Decimal)
			for _, row := range rows {
				d := obj(row["derived"])
				category := str(d["category"])
				if category == "" {
					category = "Uncategorised"
				}
				if by == "breakdown" {
					category = str(d["type"]) + "\x00" + category
				}
				totals[category] = totals[category].Add(decimalValue(d["effective_budget_amount_eur"]))
			}
			if by == "category" {
				categories := object{}
				for name, total := range totals {
					categories[name] = money(total)
				}
				item["categories"] = categories
			} else {
				items := []object{}
				for _, key := range slices.Sorted(maps.Keys(totals)) {
					kind, category, _ := strings.Cut(key, "\x00")
					items = append(items, object{"type": kind, "category": category, "amount_eur": money(totals[key])})
				}
				item["items"] = items
			}
		}
		result = append(result, item)
	}
	return result
}

func ledgerAggregate(rows []object, months period, field string) []object {
	values := make(map[string]decimal.Decimal)
	counts := make(map[string]int)
	names := []string{}
	for _, row := range budgetRows(rows, months) {
		d := obj(row["derived"])
		name := str(row[field])
		if field == "category" {
			name = str(d[field])
		}
		if name == "" {
			name = "Unknown"
		}
		if counts[name] == 0 {
			names = append(names, name)
		}
		values[name] = values[name].Add(decimalValue(d["effective_budget_amount_eur"]))
		counts[name]++
	}
	slices.SortStableFunc(names, func(a, b string) int { return values[a].Cmp(values[b]) })
	result := make([]object, 0, len(names))
	for _, name := range names {
		result = append(result, object{"name": name, "total": money(values[name]), "count": counts[name]})
	}
	return result
}

func worthRow(day string, assets, liabilities decimal.Decimal) object {
	return object{"date": day, "assets": money(assets), "liabilities": money(liabilities.Neg()), "net": money(assets.Sub(liabilities))}
}

func netWorth(grid [][]any) object {
	if len(grid) == 0 {
		return object{"available": false, "reason": "no snapshot tab"}
	}
	columns := make(map[string]int)
	for i, value := range grid[0] {
		name := strings.ToLower(cellText(value))
		if _, exists := columns[name]; !exists {
			columns[name] = i
		}
	}
	col := func(names ...string) int {
		for _, name := range names {
			if index, exists := columns[name]; exists {
				return index
			}
		}
		return -1
	}
	dateColumn := col("date")
	if dateColumn >= 0 && col("mortgage (owed)") >= 0 {
		return horizontalWorth(grid[1:], col)
	}
	amountColumn := col("amount eur", "balance eur", "amount", "balance")
	if dateColumn < 0 || amountColumn < 0 {
		return object{"available": false, "reason": "snapshot tab missing Date or amount column"}
	}
	typeColumn, labelColumn, subtotal := col("type"), col("item", "holding", "account", "description", "name"), col("subtotal", "is subtotal")
	type balance struct{ assets, liabilities decimal.Decimal }
	balances := make(map[string]balance)
	for _, row := range grid[1:] {
		day := sheetDate(cell(row, dateColumn))
		value, ok := sheetMoney(cell(row, amountColumn))
		if day == "" || !ok {
			continue
		}
		total := balances[day]
		if !strings.EqualFold(cellText(cell(row, subtotal)), "YES") && !strings.HasPrefix(strings.ToLower(cellText(cell(row, labelColumn))), "total") {
			if strings.Contains(strings.ToLower(cellText(cell(row, typeColumn))), "liab") {
				total.liabilities = total.liabilities.Add(value.Abs())
			} else {
				total.assets = total.assets.Add(value)
			}
		}
		balances[day] = total
	}
	history := []object{}
	for _, day := range slices.Sorted(maps.Keys(balances)) {
		total := balances[day]
		history = append(history, worthRow(day, total.assets, total.liabilities))
	}
	if len(history) == 0 {
		return object{"available": false, "reason": "no dated balances parsed"}
	}
	return object{"available": true, "latest": history[len(history)-1], "history": history, "currency": "EUR"}
}

func horizontalWorth(rows [][]any, col func(...string) int) object {
	names := []string{"supersaver", "boi goalsaver", "boi current account", "revolut", "monzo",
		"pension mercer workday", "pension efx new ireland", "pension sie zurich", "dejiro", "apartment value"}
	dates := make(map[string]bool)
	balances := make(map[string]object)
	warnings := []string{}
	for index, row := range rows {
		day := sheetDate(cell(row, col("date")))
		if day == "" {
			continue
		}
		warn := func(message string) { warnings = append(warnings, fmt.Sprintf("row %d: %s", index+2, message)) }
		if dates[day] {
			warn("duplicate snapshot date " + day)
			delete(balances, day)
			continue
		}
		dates[day] = true
		holdings := make(map[string]decimal.Decimal)
		missing := []string{}
		for _, name := range append(slices.Clone(names), "mortgage (owed)") {
			if amount, ok := sheetMoney(cell(row, col(name))); ok {
				holdings[name] = amount
			} else {
				missing = append(missing, name)
			}
		}
		for _, group := range []struct {
			name string
			keys []string
		}{{"cash totals", names[:5]}, {"pension totals", names[5:8]}} {
			expected, ok := sheetMoney(cell(row, col(group.name)))
			total := decimal.Zero
			for _, key := range group.keys {
				value, exists := holdings[key]
				ok = ok && exists
				total = total.Add(value)
			}
			if ok && total.Sub(expected).Abs().GreaterThan(decimal.New(1, -2)) {
				warn(group.name + " does not match holdings")
			}
		}
		if len(missing) != 0 {
			warn("incomplete snapshot: " + strings.Join(missing, ", "))
			continue
		}
		assets := decimal.Zero
		for _, name := range names {
			assets = assets.Add(holdings[name])
		}
		balances[day] = worthRow(day, assets, holdings["mortgage (owed)"].Abs())
	}
	history := []object{}
	for _, day := range slices.Sorted(maps.Keys(balances)) {
		history = append(history, balances[day])
	}
	if len(history) == 0 {
		return object{"available": false, "reason": "no complete dated balances", "warnings": warnings}
	}
	return object{"available": true, "latest": history[len(history)-1], "history": history, "currency": "EUR",
		"warnings": warnings, "provisional": len(warnings) > 0}
}

func compareLedgerRows(a, b object, field string) int {
	switch field {
	case "amount_eur":
		if result := strings.Compare(str(a[field]), str(b[field])); result != 0 {
			return result
		}
	case "row":
	default:
		if result := strings.Compare(str(a[field]), str(b[field])); result != 0 {
			return result
		}
	}
	return cmp.Compare(amount(a["row"]), amount(b["row"]))
}
