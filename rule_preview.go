package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/shopspring/decimal"
)

var transferEvents = strings.Fields("internal_transfer food_pot_transfer savings_transfer sinking_contribution_receiving sinking_payment_transfer sinking_balance_migration")
var sinkingEvents = strings.Fields("sinking_contribution_outgoing sinking_contribution_receiving sinking_payment_transfer covered_sinking_bill sinking_balance_migration sinking_release sinking_unused_refund")
var releaseEvents = []string{"sinking_release", "sinking_unused_refund"}
var sinkingPurposes = []string{"apartment_management_fee", "local_property_tax"}
var excludedEvents = []string{"confirmed_duplicate", "reverted", "failed"}
var lptPattern = regexp.MustCompile(`\blpt\b`)

const sharedSinking = "shared_sinking_fund"

func recognizedPurpose(purpose string) bool {
	return purpose == sharedSinking || slices.Contains(sinkingPurposes, purpose)
}

func containsAny(text string, parts ...string) bool {
	return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(text, part) })
}

func classifyPreview(raw object) object {
	row := maps.Clone(raw)
	status := strings.ToLower(strings.TrimSpace(str(row["review_status"])))
	if status == "confirmed duplicate" || (status == "resolved duplicate" && row["include_provisional_totals"] != "YES") {
		row["event_type"] = "confirmed_duplicate"
	} else if status == "reverted" || status == "failed" {
		row["event_type"] = status
	}
	if str(row["event_type"]) != "" {
		return row
	}
	parts := []string{}
	for _, field := range []string{"description", "merchant", "category", "notes", "source_references"} {
		parts = append(parts, str(row[field]))
	}
	text := strings.ToLower(strings.Join(parts, " "))
	description := strings.ToLower(str(row["description"]))
	kind, category := str(row["type"]), str(row["category"])
	amount := decimalValue(row["amount_eur"])
	var event, purpose string
	if containsAny(text, "sinking fund", "sinking balance migration") {
		switch {
		case kind == "Transfer" && containsAny(text, "sinking balance migration", "sinking fund migration"):
			event = "sinking_balance_migration"
		case strings.Contains(text, "unused") && amount.IsPositive() && (kind == "Refund" || (kind == "Transfer" && strings.Contains(text, "refund"))):
			event, purpose = "sinking_unused_refund", sharedSinking
		case strings.Contains(text, "release") && amount.IsPositive() && (kind == "Refund" || kind == "Transfer"):
			event, purpose = "sinking_release", sharedSinking
		case kind == "Expense" && amount.IsNegative() &&
			(containsAny(text, "management fee", "local property tax") || lptPattern.MatchString(text)) &&
			containsAny(text, "paid from sinking fund", "funded by sinking fund", "funded from sinking fund", "unfunded portion", "already apportioned"):
			event, purpose = "covered_sinking_bill", "local_property_tax"
			if strings.Contains(text, "management fee") {
				purpose = "apartment_management_fee"
			}
		case ((kind == "Transfer" && !amount.IsZero()) || (kind == "Expense" && amount.IsNegative())) &&
			(strings.Contains(description, "sinking fund") || category == "Sinking Fund" || (kind == "Expense" && category == "Tax")) &&
			(containsAny(text, "contribution", "allocation", "transfer to sinking fund") || (category == "Sinking Fund" && kind == "Expense")):
			event, purpose = "sinking_contribution_receiving", sharedSinking
			if amount.IsNegative() {
				event = "sinking_contribution_outgoing"
			}
		case kind == "Transfer":
			event = "sinking_payment_transfer"
		}
	} else if kind == "Transfer" {
		event = "internal_transfer"
		if containsAny(text, "degiro", "dejiro") {
			event = "investment_principal_transfer"
		}
	}
	if event == "" {
		event = map[string]string{"Income": "external_income", "Expense": "ordinary_expense", "Refund": "merchant_refund_or_reimbursement"}[kind]
	}
	if event != "" {
		row["event_type"], row["event_inferred"] = event, true
		if event == "covered_sinking_bill" || slices.Contains(releaseEvents, event) || (event == "sinking_contribution_outgoing" && kind != "Expense") {
			if _, present := row["recognition_status"]; !present {
				row["recognition_status"] = "unknown"
			}
		}
	}
	if purpose != "" {
		row["fund_purpose"] = purpose
	}
	return row
}

func predicateMatches(rule, row object) bool {
	operator := str(rule["operator"])
	if operator == "always" {
		return true
	}
	actual, expected := row[str(rule["field"])], str(rule["value"])
	if actual == nil {
		return false
	}
	text, wanted := strings.ToLower(cellText(actual)), strings.ToLower(strings.TrimSpace(expected))
	switch operator {
	case "equals":
		return text == wanted
	case "not_equals":
		return text != wanted
	case "contains":
		return strings.Contains(text, wanted)
	case "in", "not_in":
		found := slices.ContainsFunc(strings.Split(wanted, "|"), func(option string) bool {
			option = strings.TrimSpace(option)
			return option != "" && option == text
		})
		return found == (operator == "in")
	default:
		left, leftOK := exactDecimal(actual)
		right, rightOK := exactDecimal(expected)
		if !leftOK || !rightOK {
			return false
		}
		comparison := left.Cmp(right)
		return map[string]bool{"gt": comparison > 0, "gte": comparison >= 0, "lt": comparison < 0, "lte": comparison <= 0}[operator]
	}
}

func matchingEffects(active []object, row object) ([]object, []object) {
	matches, selected := []object{}, []object{}
	seen := make(map[string]bool)
	for _, rule := range active {
		if predicateMatches(rule, row) {
			matches = append(matches, rule)
			effect := ruleEffects[str(rule["action"])]
			if !seen[effect] {
				selected = append(selected, rule)
				seen[effect] = true
			}
		}
	}
	return matches, selected
}

func previewWarning(derived object, warning string) {
	warnings, _ := derived["warnings"].([]string)
	if !slices.Contains(warnings, warning) {
		derived["warnings"] = append(warnings, warning)
	}
	if warning != "source_accounting_preserved" {
		derived["review"] = true
	}
}

func unsureEvent(row object) bool {
	return flag(row["event_inferred"]) || row["recognition_status"] == "unknown"
}

func ruleOutcome(rule object) object {
	return object{"rule_id": rule["rule_id"], "action": rule["action"], "action_value": str(rule["action_value"])}
}

func initialPreview(row object, selected []object) object {
	kind, category, event := row["type"], row["category"], str(row["event_type"])
	recognized := (event == "sinking_contribution_outgoing" && kind == "Expense") || (slices.Contains(releaseEvents, event) && kind == "Refund")
	sourceSinking := recognized || (slices.Contains(sinkingEvents, event) && unsureEvent(row))
	derived := object{"warnings": []string{}, "review": false}
	var reason any
	if row["include_provisional_totals"] != "YES" {
		reason = "sheet_inclusion_not_yes"
	}
	var categoryRule object
	applied := []object{}
	for _, rule := range selected {
		action, value := str(rule["action"]), str(rule["action_value"])
		if actionValueError(rule) != "" {
			previewWarning(derived, "invalid_rule_action_value")
			continue
		}
		switch action {
		case "exclude":
			if reason == nil {
				reason = "rule_exclusion"
			}
		case "classify":
			if sourceSinking || slices.Contains(sinkingEvents, event) || slices.Contains(transferEvents, event) || event == "investment_principal_transfer" {
				previewWarning(derived, "source_accounting_preserved")
				continue
			}
			newKind, newCategory, assigned := strings.Cut(value, ":")
			kind = newKind
			if assigned {
				category = strings.TrimSpace(newCategory)
			}
		case "set_category":
			if sourceSinking {
				previewWarning(derived, "source_accounting_preserved")
				continue
			}
			categoryRule = rule
		case "allocate", "reverse":
			amount, purpose := decimalValue(row["amount_eur"]), str(row["fund_purpose"])
			eligible := (action == "allocate" && event == "covered_sinking_bill" && slices.Contains(sinkingPurposes, purpose) && amount.IsNegative()) ||
				(action == "reverse" && slices.Contains(releaseEvents, event) && recognizedPurpose(purpose) && amount.IsPositive())
			if sourceSinking || !eligible {
				warning := "rule_context_not_supported"
				if sourceSinking {
					warning = "source_accounting_preserved"
				}
				previewWarning(derived, warning)
				continue
			}
		case "flag":
			derived["review"] = true
		}
		applied = append(applied, ruleOutcome(rule))
	}
	if categoryRule != nil {
		category = categoryRule["action_value"]
	}
	derived["excluded"], derived["exclusion_reason"] = reason != nil, reason
	derived["type"], derived["category"], derived["applied_rules"] = kind, category, applied
	return derived
}

func previewExclude(row object, reason string, review bool) {
	d := obj(row["derived"])
	d["excluded"], d["exclusion_reason"] = true, reason
	if review {
		d["review"] = true
	}
}

func previewDeduplicate(rows []object) {
	byID, byReceipt := make(map[string][]object), make(map[string][]object)
	for _, row := range rows {
		tid := str(row["transaction_id"])
		switch {
		case slices.Contains(excludedEvents, str(row["event_type"])) || row["amount_eur"] == nil ||
			str(row["date"]) == "" || str(row["month"]) == "" || tid == "":
			previewExclude(row, "invalid_or_excluded_event", true)
		case row["include_provisional_totals"] == "YES":
			byID[tid] = append(byID[tid], row)
		}
	}
	for _, group := range byID {
		if len(group) < 2 {
			continue
		}
		varied := false
		for _, row := range group[1:] {
			for _, key := range strings.Fields("date month amount_eur type account description category merchant event_type fund_purpose event_inferred recognition_status receipt_group_id") {
				if row[key] != group[0][key] {
					varied = true
					break
				}
			}
		}
		reason, start := "duplicate_transaction_id", 1
		if varied {
			reason, start = "conflicting_transaction_id", 0
		}
		for _, row := range group[start:] {
			previewExclude(row, reason, true)
		}
	}
	for _, row := range rows {
		if key := str(row["receipt_group_id"]); key != "" && !flag(obj(row["derived"])["excluded"]) {
			byReceipt[key] = append(byReceipt[key], row)
		}
	}
	for _, rows := range byReceipt {
		full := -1
		total := decimal.Zero
		for index, row := range rows {
			if row["review_status"] != "Allocation" {
				if full >= 0 {
					full = -1
					break
				}
				full = index
			} else {
				total = total.Add(decimalValue(row["amount_eur"]))
			}
		}
		if len(rows) > 1 && full >= 0 && total.Equal(decimalValue(rows[full]["amount_eur"])) {
			for index, row := range rows {
				if index != full {
					previewExclude(row, "receipt_allocation_duplicate", false)
				}
			}
		}
	}
}

func previewCoverage(rows []object) map[int]decimal.Decimal {
	indexes := make([]int, len(rows))
	for i := range rows {
		indexes[i] = i
	}
	slices.SortStableFunc(indexes, func(a, b int) int { return compareLedgerRows(rows[a], rows[b], "date") })
	verified := make(map[string]decimal.Decimal)
	covered := make(map[int]decimal.Decimal)
	consume := func(purpose string, requested decimal.Decimal) decimal.Decimal {
		pools := []string{purpose}
		if slices.Contains(sinkingPurposes, purpose) {
			pools = append(pools, sharedSinking)
		}
		matched := decimal.Zero
		for _, pool := range pools {
			amount := decimal.Min(requested.Sub(matched), verified[pool])
			verified[pool], matched = verified[pool].Sub(amount), matched.Add(amount)
		}
		return matched
	}
	for _, index := range indexes {
		row := rows[index]
		d := obj(row["derived"])
		event, purpose := str(row["event_type"]), str(row["fund_purpose"])
		amount, uncertain, excluded := decimalValue(row["amount_eur"]), unsureEvent(row), flag(d["excluded"])
		if !recognizedPurpose(purpose) || (excluded && d["exclusion_reason"] != "sheet_inclusion_not_yes") {
			continue
		}
		switch {
		case event == "covered_sinking_bill" && slices.Contains(sinkingPurposes, purpose) && amount.IsNegative():
			if uncertain || excluded {
				verified[purpose], verified[sharedSinking] = decimal.Zero, decimal.Zero
			} else {
				covered[index] = consume(purpose, amount.Abs())
			}
		case event == "sinking_contribution_outgoing" && amount.IsNegative() && !excluded && !uncertain:
			verified[purpose] = verified[purpose].Sub(amount)
		case slices.Contains(releaseEvents, event) && amount.IsPositive():
			if row["type"] == "Refund" && uncertain && purpose == sharedSinking {
				clear(verified)
			} else if row["type"] == "Refund" || (!uncertain && !excluded) {
				covered[index] = consume(purpose, amount)
			}
		}
	}
	return covered
}

func chooseOutcome(rules []object) object {
	for _, rule := range rules {
		if ruleEffects[str(rule["action"])] == "accounting" {
			return rule
		}
	}
	if len(rules) != 0 {
		return rules[0]
	}
	return nil
}

func finalizePreview(row object, covered decimal.Decimal) {
	d := obj(row["derived"])
	event, purpose, sourceType := str(row["event_type"]), str(row["fund_purpose"]), row["type"]
	amount, uncertain, excluded := decimalValue(row["amount_eur"]), unsureEvent(row), flag(d["excluded"])
	effective, transfer, investment := decimal.Zero, decimal.Zero, decimal.Zero
	if excluded {
		d["type"], d["category"] = sourceType, row["category"]
		if event == "covered_sinking_bill" && d["exclusion_reason"] == "sheet_inclusion_not_yes" {
			previewWarning(d, "sinking_bill_allocation_requires_ledger_evidence")
		}
	} else {
		switch {
		case slices.Contains(transferEvents, event):
			d["type"], transfer = "Transfer", amount
		case event == "investment_principal_transfer":
			d["type"], investment = "Transfer", amount
		case event == "sinking_contribution_outgoing" && recognizedPurpose(purpose) && amount.IsNegative():
			if uncertain && sourceType != "Expense" {
				d["type"] = sourceType
				previewWarning(d, "sinking_contribution_requires_ledger_recognition")
				if sourceType == "Transfer" {
					transfer = amount
				}
			} else {
				d["type"], effective = "Expense", amount
			}
		case event == "covered_sinking_bill" && slices.Contains(sinkingPurposes, purpose) && amount.IsNegative():
			d["type"], effective = "Expense", amount.Add(covered)
			previewWarning(d, "sinking_opening_balance_unverified")
			if uncertain {
				previewWarning(d, "sinking_bill_allocation_requires_ledger_evidence")
			}
		case slices.Contains(releaseEvents, event) && recognizedPurpose(purpose) && amount.IsPositive():
			switch {
			case sourceType == "Refund":
				d["type"], effective = "Refund", amount
			case uncertain:
				d["type"] = sourceType
				if sourceType == "Transfer" {
					transfer = amount
				}
				previewWarning(d, "sinking_release_requires_ledger_recognition")
			default:
				d["type"], effective = "Refund", covered
				if amount.GreaterThan(covered) {
					previewWarning(d, "unrecognised_release_amount")
				}
			}
		case budgetType[str(d["type"])] != "":
			effective = amount
		}
	}
	applied := []object{}
	for _, rule := range objects(d["applied_rules"]) {
		action := str(rule["action"])
		if action == "flag" || (action == "exclude" && d["exclusion_reason"] == "rule_exclusion") ||
			(!excluded && (action == "classify" || action == "set_category" || ((action == "allocate" || action == "reverse") && !covered.IsZero()))) {
			applied = append(applied, rule)
		}
	}
	outcome := chooseOutcome(applied)
	d["applied_rules"], d["rule_id"], d["action"], d["action_value"] = applied, outcome["rule_id"], outcome["action"], str(outcome["action_value"])
	d["effective_budget_amount_eur"], d["investment_amount_eur"], d["transfer_amount_eur"] = money(effective), money(investment), money(transfer)
}

func previewRules(rules, samples []object) []object {
	active := activeRules(rules)
	rows := make([]object, len(samples))
	results := make([]object, len(samples))
	for i, raw := range samples {
		row := classifyPreview(raw)
		matches, selected := matchingEffects(active, row)
		row["derived"] = initialPreview(row, selected)
		rows[i] = row
		publicMatches := []object{}
		for _, rule := range matches {
			item := ruleOutcome(rule)
			item["priority"] = rule["priority"]
			publicMatches = append(publicMatches, item)
		}
		results[i] = object{"index": i, "matches": publicMatches, "selected": selected}
	}
	previewDeduplicate(rows)
	coverage := previewCoverage(rows)
	for i, row := range rows {
		finalizePreview(row, coverage[i])
		result, d := results[i], obj(row["derived"])
		outcome := d
		if d["rule_id"] == nil {
			for _, key := range []string{"transaction_id", "date", "month", "amount_eur", "include_provisional_totals"} {
				if _, exists := samples[i][key]; !exists {
					outcome = chooseOutcome(objects(result["selected"]))
					break
				}
			}
		}
		var public any
		if outcome["rule_id"] != nil {
			public = ruleOutcome(outcome)
		}
		result["outcome"], result["derived"] = public, d
		delete(result, "selected")
	}
	return results
}

func validateRuleSamples(rows []any) error {
	if len(rows) == 0 || len(rows) > 100 {
		return fail(400, "rows must be a non-empty list of at most 100 sample rows")
	}
	for _, sample := range rows {
		row := obj(sample)
		if row == nil || len(row) > 32 {
			return fail(400, "each row must be an object of at most 32 named fields")
		}
		for key, value := range row {
			if !textBetween(key, 0, 64) {
				return fail(400, "each row must be an object of at most 32 named fields")
			}
			if value == nil {
				continue
			}
			switch {
			case key == "amount_eur" || key == "fee_eur":
				if _, ok := exactDecimal(value); !ok {
					return fail(400, key+" must be a finite number")
				}
			case slices.Contains(ruleRowFields, key):
				if _, ok := value.(string); !ok {
					return fail(400, key+" must be text")
				}
			case key == "row":
				if _, ok := integer(value); !ok {
					return fail(400, "row must be an integer")
				}
			default:
				switch value.(type) {
				case string, json.Number, float64, int, int64, bool:
				default:
					return fail(400, "sample row values must be text, numbers, booleans or null")
				}
			}
		}
	}
	return nil
}

func (s *server) rulesTest(w http.ResponseWriter, r *http.Request, id identity) {
	data, ok := readBody(r)
	if !ok {
		finishRules(w, 400, nil, fail(400, "Supply a JSON object."))
		return
	}
	if err := validateRuleSamples(array(data["rows"])); err != nil {
		finishRules(w, 400, nil, err)
		return
	}
	var wanted map[string]bool
	if raw := data["rule_ids"]; raw != nil {
		wanted = make(map[string]bool)
		ids := array(raw)
		if ids == nil || slices.ContainsFunc(ids, func(value any) bool { _, ok := value.(string); return !ok }) {
			finishRules(w, 400, nil, fail(400, "rule_ids must be a list of rule IDs"))
			return
		}
		for _, key := range ids {
			wanted[str(key)] = true
		}
	}
	var result object
	err := s.withRules(r.Context(), id, func(set *ruleSet) error {
		rules := []object{}
		for key, rule := range set.rules {
			if wanted == nil || wanted[key] {
				rules = append(rules, rule)
			}
		}
		result = object{"results": previewRules(rules, objects(data["rows"])), "conflicts": ruleConflicts(rules), "rule_set_version": set.version}
		return nil
	})
	finishRules(w, 200, result, err)
}
