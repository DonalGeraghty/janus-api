// Package finance contains deterministic ledger accounting independent of HTTP and storage.
package finance

import (
	"fmt"
	"maps"
	"regexp"
	"strings"

	"github.com/shopspring/decimal"
)

type object = map[string]any

var monthPattern = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)

func str(value any) string {
	text, _ := value.(string)
	return text
}

func flag(value any) bool {
	enabled, _ := value.(bool)
	return enabled
}

func obj(value any) object {
	data, _ := value.(object)
	return data
}

func CellText(value any) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func Nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}

func ExactDecimal(value any) (decimal.Decimal, bool) {
	text := CellText(value)
	if len(text) > 160 {
		return decimal.Zero, false
	}
	result, err := decimal.NewFromString(text)
	if err != nil || result.Exponent() < -100 || result.Exponent() > 100 {
		return decimal.Zero, false
	}
	return result, true
}

func Money(value decimal.Decimal) string { return value.StringFixedBank(2) }

func DecimalValue(value any) decimal.Decimal {
	result, _ := ExactDecimal(value)
	return result
}

var budgetType = map[string]string{"Income": "income", "Expense": "spending", "Refund": "refunds"}

func Rows(rows []object) []object {
	counts := make(map[string]int)
	for _, row := range rows {
		counts[str(row["transaction_id"])]++
	}
	result := make([]object, 0, len(rows))
	for _, raw := range rows {
		kind, month, day := str(raw["type"]), str(raw["month"]), str(raw["date"])
		id, included := str(raw["transaction_id"]), str(raw["include_provisional_totals"])
		value, ok := ExactDecimal(raw["amount_eur"])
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
			"exclusion_reason": Nullable(reason), "review": len(warnings) != 0, "warnings": warnings,
			"applied_rules": []object{}, "rule_id": nil, "action": nil, "action_value": "",
			"effective_budget_amount_eur": Money(value), "investment_amount_eur": "0.00", "transfer_amount_eur": "0.00",
		}
		result = append(result, row)
	}
	return result
}

func Totals(rows []object) object {
	sum := map[string]decimal.Decimal{}
	count := 0
	for _, row := range rows {
		data := obj(row["derived"])
		if key := budgetType[str(data["type"])]; key != "" && !flag(data["excluded"]) {
			sum[key] = sum[key].Add(DecimalValue(data["effective_budget_amount_eur"]))
			count++
		}
	}
	return object{"income": Money(sum["income"]), "spending": Money(sum["spending"]), "refunds": Money(sum["refunds"]),
		"transfers": "0.00", "investment": "0.00", "rows": count, "net": Money(sum["income"].Add(sum["spending"]).Add(sum["refunds"]))}
}

// BudgetType returns the budget total key for a recognised ledger type.
func BudgetType(kind string) string { return budgetType[kind] }
