package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const ruleCollection = "/finance_rules"
const ruleHistory = "/finance_rule_history"

var ruleIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var ruleFields = strings.Fields("scope name type field operator value action action_value priority status source_section description")
var ruleHeader = append([]string{"rule_id"}, ruleFields...)
var ruleScopes = []string{"janus", "chatgpt_workflow"}
var ruleTypes = []string{"accounting", "reporting", "workflow", "categorisation"}
var ruleStatuses = []string{"active", "review", "disabled"}
var ruleOperators = strings.Fields("always equals not_equals in not_in contains gt gte lt lte")
var ruleRowFields = strings.Fields("transaction_id date month account description merchant amount_eur fee_eur type category spending_class review_status include_provisional_totals fund_purpose recognition_status asset_type receipt_group_id event_type")
var ruleEffects = map[string]string{
	"classify": "accounting", "exclude": "accounting", "allocate": "accounting", "reverse": "accounting",
	"set_category": "category", "flag": "review",
}
var policyActions = strings.Fields(`
	allow include read_combined_only use_eur use_dublin sum_eligible_signed avoid_double_fee monthly_net_waterfall
	calendar_month_filters label_provisional assets_minus_liabilities no_double_payroll explicit_ratio require_valid_budget
	count_once preserve_vocabulary show_snapshot_age same_financial_services no_ledger_writes exact_money distinguish_returns
	no_automatic_reclassification preserve_raw match_before_add verify_group_total five_exports flag_gap check_coverage
	match_multiset match_bank_id match_economic_event match_counterparties reconcile_anchors disclose_exceptions readback
	restrict_changes backup_before_restructure flag_known_limits require_evidence
`)

func (s *server) ruleRoutes(mux *http.ServeMux) {
	for _, entry := range []struct {
		pattern  string
		endpoint authenticatedHandler
	}{
		{"GET /api/finance/rules", s.rulesList},
		{"POST /api/finance/rules", s.ruleWrite},
		{"DELETE /api/finance/rules", s.ruleDeleteAll},
		{"PUT /api/finance/rules/{rule_id}", s.ruleWrite},
		{"DELETE /api/finance/rules/{rule_id}", s.ruleWrite},
		{"GET /api/finance/rules/export", s.rulesExport},
		{"POST /api/finance/rules/import", s.rulesImport},
		{"POST /api/finance/rules/test", s.rulesTest},
		{"GET /api/finance/rules/history", s.rulesHistory},
		{"POST /api/finance/rules/restore/{version}", s.rulesRestore},
	} {
		mux.HandleFunc(entry.pattern, s.financeProtected(entry.endpoint))
	}
}

func knownAction(action string) bool {
	return ruleEffects[action] != "" || slices.Contains(policyActions, action)
}

func actionValueError(rule object) string {
	action, value := str(rule["action"]), str(rule["action_value"])
	switch action {
	case "classify":
		kind, category, hasCategory := strings.Cut(value, ":")
		if (budgetType[kind] == "" && kind != "Transfer") || (hasCategory && strings.TrimSpace(category) == "") {
			return "classify requires Income, Expense, Refund or Transfer, optionally followed by :Category"
		}
	case "set_category":
		if strings.TrimSpace(value) == "" {
			return "set_category requires a category"
		}
	case "allocate", "reverse":
		expected := map[string]string{"allocate": "unfunded_portion_only", "reverse": "previously_recognised_expense"}[action]
		if value != expected {
			return action + " requires action_value '" + expected + "'"
		}
	}
	return ""
}

func validateRule(rule object, strict bool) (object, []string) {
	clean := clone(rule)
	for _, key := range ruleHeader {
		if text, ok := clean[key].(string); ok {
			clean[key] = strings.TrimSpace(text)
		}
	}
	problems := []string{}
	if id := str(clean["rule_id"]); !ruleIDPattern.MatchString(id) {
		problems = append(problems, "invalid rule_id "+quotedCell(id))
	}
	for _, field := range []struct {
		key    string
		values []string
	}{{"scope", ruleScopes}, {"type", ruleTypes}, {"operator", ruleOperators}} {
		if !slices.Contains(field.values, str(clean[field.key])) {
			problems = append(problems, field.key+" must be one of "+strings.Join(field.values, ", "))
		}
	}
	if name := clean["name"]; str(name) == "" {
		problems = append(problems, "name is required")
	} else if !textBetween(name, 1, 120) {
		problems = append(problems, "name must be at most 120 characters")
	}
	field, operator := str(clean["field"]), str(clean["operator"])
	if operator == "always" && field != "*" {
		problems = append(problems, "operator 'always' requires field '*'")
	} else if operator != "always" && slices.Contains(ruleOperators, operator) && !slices.Contains(ruleRowFields, field) {
		problems = append(problems, "field must be one of "+strings.Join(ruleRowFields, ", ")+" or '*'")
	}
	review := actionValueError(clean)
	if action := str(clean["action"]); !knownAction(action) {
		review = "unsupported action " + quotedCell(action)
	}
	if review != "" {
		if strict {
			problems = append(problems, review)
		} else {
			clean["review_reason"] = review
			if clean["status"] == "active" {
				clean["status"] = "review"
			}
		}
	}
	status := str(clean["status"])
	if !slices.Contains(ruleStatuses, status) && !(strict && status == "deleted") {
		problems = append(problems, "status must be one of "+strings.Join(ruleStatuses, ", "))
	}
	priority, ok := ruleInteger(clean["priority"])
	if !ok || priority < 0 || priority > 100000 {
		problems = append(problems, "priority must be an integer between 0 and 100000")
	} else {
		clean["priority"] = priority
	}
	for _, field := range []struct {
		key string
		max int
	}{{"value", 500}, {"action_value", 500}, {"source_section", 200}, {"description", 2000}} {
		if value := clean[field.key]; value != nil && !textBetween(value, 0, field.max) {
			problems = append(problems, fmt.Sprintf("%s must be at most %d characters", field.key, field.max))
		}
	}
	return clean, problems
}

func ruleInteger(value any) (int, bool) {
	if text, ok := value.(string); ok {
		result, err := strconv.Atoi(strings.TrimSpace(text))
		return result, err == nil
	}
	return integer(value)
}

func rulePublic(rule object) object {
	result := object{}
	for _, key := range append(slices.Clone(ruleHeader), "revision", "created_at", "updated_at", "review_reason") {
		if value, ok := rule[key]; ok {
			result[key] = value
		}
	}
	return result
}

func ruleContent(rule object) object {
	result := object{}
	for _, key := range ruleFields {
		value, ok := rule[key]
		if !ok {
			value = ""
		}
		result[key] = value
	}
	return result
}

func sameRule(left, right object) bool {
	for _, key := range ruleFields {
		if key == "priority" {
			l, lok := ruleInteger(left[key])
			r, rok := ruleInteger(right[key])
			if lok && rok && l == r {
				continue
			}
		}
		if left[key] != right[key] {
			return false
		}
	}
	return true
}

type ruleSet struct {
	tx       *transaction
	id       identity
	rules    map[string]object
	settings object
	version  int
	now      string
}

func (s *server) withRules(ctx context.Context, id identity, action func(*ruleSet) error) error {
	return s.account(ctx, id, func(tx *transaction, _ object) error {
		docs, err := tx.list(id.path()+ruleCollection, 0)
		if err != nil {
			return err
		}
		settings, err := tx.get(id.path() + financeSettingsPath)
		if err != nil {
			return err
		}
		if settings == nil {
			settings = object{}
		}
		rules := make(map[string]object, len(docs))
		for _, doc := range docs {
			doc.data["rule_id"] = doc.id
			rules[doc.id] = doc.data
		}
		version, _ := integer(settings["rule_set_version"])
		return action(&ruleSet{tx, id, rules, settings, version, iso(s.now().UTC())})
	})
}

func (set *ruleSet) record(writes map[string]object, summary string) int {
	if len(writes) == 0 {
		return set.version
	}
	changed := slices.Sorted(maps.Keys(writes))
	for _, id := range changed {
		set.tx.set(set.id.path()+ruleCollection+"/"+id, writes[id])
		set.rules[id] = writes[id]
	}
	snapshot := []object{}
	for _, id := range slices.Sorted(maps.Keys(set.rules)) {
		snapshot = append(snapshot, set.rules[id])
	}
	set.version++
	history := object{
		"version": set.version, "created_at": set.now, "actor": set.id.email, "summary": summary,
		"changed_rule_ids": changed, "rule_count": len(snapshot), "rules": snapshot,
	}
	set.settings["rule_set_version"], set.settings["updated_at"] = set.version, set.now
	set.tx.set(set.id.path()+ruleHistory+"/"+strconv.Itoa(set.version), history)
	set.tx.set(set.id.path()+financeSettingsPath, set.settings)
	return set.version
}

func (set *ruleSet) visible(includeDeleted bool, scope, status string, public bool) []object {
	result := []object{}
	for _, id := range slices.Sorted(maps.Keys(set.rules)) {
		rule := set.rules[id]
		if (!includeDeleted && rule["status"] == "deleted") || (scope != "" && rule["scope"] != scope) ||
			(status != "" && rule["status"] != status) {
			continue
		}
		if public {
			rule = rulePublic(rule)
		}
		result = append(result, rule)
	}
	return result
}

func (set *ruleSet) history(includeSnapshots bool) ([]object, error) {
	docs, err := set.tx.list(set.id.path()+ruleHistory, 0)
	if err != nil {
		return nil, err
	}
	result := make([]object, 0, len(docs))
	for _, doc := range docs {
		entry := doc.data
		version, err := strconv.Atoi(doc.id)
		if err != nil {
			return nil, err
		}
		entry["version"] = version
		if !includeSnapshots {
			fields := []string{"version", "created_at", "actor", "summary", "changed_rule_ids", "rule_count"}
			entry = object{}
			for _, key := range fields {
				entry[key] = doc.data[key]
			}
		}
		result = append(result, entry)
	}
	slices.SortFunc(result, func(left, right object) int { return right["version"].(int) - left["version"].(int) })
	return result, nil
}

func finishRules(w http.ResponseWriter, status int, result object, err error) {
	if err != nil {
		failure(w, err, 503, "Finance storage is unavailable")
		return
	}
	success(w, status, result)
}

func (s *server) rulesList(w http.ResponseWriter, r *http.Request, id identity) {
	args := r.URL.Query()
	var result object
	err := s.withRules(r.Context(), id, func(set *ruleSet) error {
		result = object{"rules": set.visible(args.Get("include_deleted") == "true", args.Get("scope"), args.Get("status"), true),
			"rule_set_version": set.version}
		return nil
	})
	finishRules(w, 200, result, err)
}

func invalidRule(message string) *apiError {
	return &apiError{400, object{"status": "error", "error": "Invalid rule data", "message": message}}
}

func ruleInput(data object, create bool) (object, error) {
	keys := append(slices.Clone(ruleFields), "revision")
	if create {
		keys = ruleHeader
	}
	if !keysAllowed(data, keys...) {
		return nil, invalidRule("Unexpected rule field")
	}
	body := clone(data)
	if create {
		defaults := object{"value": "", "action_value": "", "source_section": "", "description": "", "status": "active"}
		for key, defaultValue := range defaults {
			if _, present := body[key]; !present {
				body[key] = defaultValue
			}
		}
	} else {
		if revision, ok := ruleInteger(body["revision"]); !ok || revision < 1 {
			return nil, invalidRule("Supply the current rule revision")
		}
		for key, value := range body {
			if value == nil {
				delete(body, key)
			}
		}
		if len(body) == 1 {
			return nil, invalidRule("Supply at least one rule field to update")
		}
	}
	for key, value := range body {
		if key == "priority" || key == "revision" {
			number, ok := ruleInteger(value)
			if !ok || (key == "priority" && (number < 0 || number > 100000)) {
				return nil, invalidRule(key + " must be a valid integer")
			}
			body[key] = number
			continue
		}
		text, ok := value.(string)
		if !ok {
			return nil, invalidRule(key + " must be text")
		}
		body[key] = strings.TrimSpace(text)
	}
	for key, valid := range map[string][]string{"scope": ruleScopes, "type": ruleTypes, "operator": ruleOperators, "status": ruleStatuses} {
		if value, present := body[key]; present && !slices.Contains(valid, str(value)) {
			return nil, invalidRule(key + " must be one of " + strings.Join(valid, ", "))
		}
	}
	if value, present := body["field"]; present && value != "*" && !slices.Contains(ruleRowFields, str(value)) {
		return nil, invalidRule("Unsupported rule field")
	}
	if action, present := body["action"]; present && !knownAction(str(action)) {
		return nil, invalidRule("unsupported action " + quotedCell(action))
	}
	if create {
		clean, problems := validateRule(body, true)
		if len(problems) != 0 {
			return nil, invalidRule(strings.Join(problems, "; "))
		}
		body = clean
	}
	return body, nil
}

func (s *server) ruleWrite(w http.ResponseWriter, r *http.Request, id identity) {
	create, remove := r.Method == http.MethodPost, r.Method == http.MethodDelete
	data, ok := readBody(r)
	if !ok {
		finishRules(w, 400, nil, fail(400, "Supply a JSON object."))
		return
	}
	ruleID, code := r.PathValue("rule_id"), 200
	if !remove {
		var err error
		data, err = ruleInput(data, create)
		if err != nil {
			finishRules(w, 400, nil, err)
			return
		}
	}
	if create {
		ruleID, code = str(data["rule_id"]), 201
	}
	if !ruleIDPattern.MatchString(ruleID) {
		finishRules(w, 404, nil, fail(404, "Rule not found"))
		return
	}
	var result object
	err := s.withRules(r.Context(), id, func(set *ruleSet) error {
		old := set.rules[ruleID]
		rule := clone(old)
		summary := ""
		revision, _ := ruleInteger(old["revision"])
		switch {
		case create:
			if old != nil {
				return fail(409, "A rule with this ID already exists")
			}
			rule = clone(data)
			rule["created_at"] = set.now
			summary = "Created rule "
		case old == nil || (!remove && old["status"] == "deleted"):
			return fail(404, "Rule not found")
		case remove:
			if old["status"] == "deleted" {
				result = object{"rule": rulePublic(old), "rule_set_version": set.version, "deleted": false}
				return nil
			}
			expected, present := strconv.Atoi(r.URL.Query().Get("revision"))
			if present != nil {
				if inBody, ok := integer(data["revision"]); ok {
					expected, present = inBody, nil
				}
			}
			if present == nil && expected != revision {
				return fail(409, "Rule was changed by someone else; reload and retry")
			}
			rule["status"], summary = "deleted", "Deleted rule "
		default:
			if data["revision"] != revision {
				return fail(409, "Rule was changed by someone else; reload and retry")
			}
			for key, value := range data {
				if key != "revision" {
					rule[key] = value
				}
			}
			if _, problems := validateRule(rule, true); len(problems) > 0 {
				return financeError(400, "Rule validation failed", problems)
			}
			if data["action"] != nil || data["status"] != nil {
				delete(rule, "review_reason")
			}
			summary = "Updated rule "
		}
		rule["revision"], rule["updated_at"] = revision+1, set.now
		result = object{"rule": rulePublic(rule), "rule_set_version": set.record(map[string]object{ruleID: rule}, summary+ruleID)}
		if remove {
			result["deleted"] = true
		}
		return nil
	})
	finishRules(w, code, result, err)
}

func tombstoneRule(rule object, now string) object {
	result := clone(rule)
	revision, _ := ruleInteger(rule["revision"])
	result["status"], result["updated_at"], result["revision"] = "deleted", now, revision+1
	return result
}

func (s *server) ruleDeleteAll(w http.ResponseWriter, r *http.Request, id identity) {
	expected := queryInt(r.URL.Query(), "rule_set_version", -1)
	if expected < 0 {
		finishRules(w, 400, nil, fail(400, "Supply the current non-negative rule_set_version."))
		return
	}
	var result object
	err := s.withRules(r.Context(), id, func(set *ruleSet) error {
		if set.version != expected {
			return financeError(409, "The rule set changed. Review it before deleting all rules.", object{"code": "rule_set_changed"})
		}
		writes := make(map[string]object)
		for key, rule := range set.rules {
			if rule["status"] != "deleted" {
				writes[key] = tombstoneRule(rule, set.now)
			}
		}
		result = object{"deleted_count": len(writes), "rule_set_version": set.record(writes, fmt.Sprintf("Deleted all rules (%d)", len(writes)))}
		return nil
	})
	finishRules(w, 200, result, err)
}

func readRulesCSV(text string) ([]object, []string) {
	if strings.TrimSpace(text) == "" {
		return nil, []string{"CSV is empty"}
	}
	if len(text) > 256<<10 {
		return nil, []string{"CSV exceeds the 256 KiB limit"}
	}
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	headers, err := reader.Read()
	if err != nil {
		return nil, []string{"CSV has no valid header row"}
	}
	var missing, unknown, problems []string
	for _, key := range ruleHeader {
		if !slices.Contains(headers, key) {
			missing = append(missing, key)
		}
	}
	for _, key := range headers {
		if !slices.Contains(ruleHeader, key) {
			unknown = append(unknown, key)
		}
	}
	if len(missing) != 0 {
		problems = append(problems, "missing headers: "+strings.Join(missing, ", "))
	}
	if len(unknown) != 0 {
		problems = append(problems, "unknown headers: "+strings.Join(unknown, ", "))
	}
	if len(problems) != 0 {
		return nil, problems
	}
	rows := []object{}
	seen := map[string]bool{}
	for line := 2; ; line++ {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("line %d: malformed CSV", line))
			continue
		}
		if len(record) > len(headers) {
			problems = append(problems, fmt.Sprintf("line %d: more fields than headers", line))
			continue
		}
		data := object{}
		for i, key := range headers {
			data[key] = ""
			if i < len(record) {
				data[key] = strings.TrimSpace(record[i])
			}
		}
		clean, issues := validateRule(data, false)
		if len(issues) > 0 {
			for _, issue := range issues {
				problems = append(problems, fmt.Sprintf("line %d: %s", line, issue))
			}
			continue
		}
		key := str(clean["rule_id"])
		if seen[key] {
			problems = append(problems, fmt.Sprintf("line %d: duplicate rule_id %s", line, quotedCell(key)))
			continue
		}
		seen[key] = true
		rows = append(rows, clean)
	}
	return rows, problems
}

func (s *server) rulesExport(w http.ResponseWriter, r *http.Request, id identity) {
	args := r.URL.Query()
	format := "csv"
	if args.Has("format") {
		format = args.Get("format")
	}
	if format != "csv" && format != "json" {
		finishRules(w, 400, nil, fail(400, "format must be 'csv' or 'json'"))
		return
	}
	var rows []object
	var version int
	err := s.withRules(r.Context(), id, func(set *ruleSet) error {
		rows, version = set.visible(args.Get("include_deleted") == "true", "", "", false), set.version
		return nil
	})
	if err != nil || format == "json" {
		finishRules(w, 200, object{"format": format, "rules": rows, "rule_set_version": version}, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=financial_rules.csv")
	writer := csv.NewWriter(w)
	writer.UseCRLF = true
	_ = writer.Write(ruleHeader)
	for _, row := range rows {
		fields := make([]string, len(ruleHeader))
		for i, key := range ruleHeader {
			if row[key] != nil {
				fields[i] = fmt.Sprint(row[key])
			}
			if fields[i] != "" && strings.ContainsRune("=+-@\t\r", rune(fields[i][0])) {
				fields[i] = "'" + fields[i]
			}
		}
		_ = writer.Write(fields)
	}
	writer.Flush()
}

func updatedRule(existing, data object, key, now string) object {
	result := clone(existing)
	if result == nil {
		result = object{"rule_id": key, "created_at": now}
	}
	revision, _ := ruleInteger(result["revision"])
	maps.Copy(result, ruleContent(data))
	delete(result, "review_reason")
	if data["review_reason"] != nil {
		result["review_reason"] = data["review_reason"]
	}
	result["revision"], result["updated_at"] = revision+1, now
	return result
}

func (s *server) rulesImport(w http.ResponseWriter, r *http.Request, id identity) {
	data, ok := readBody(r)
	if !ok {
		finishRules(w, 400, nil, fail(400, "Supply a JSON object."))
		return
	}
	text, ok := data["csv"].(string)
	if !ok {
		finishRules(w, 400, nil, fail(400, "Supply the rules CSV text in the 'csv' field"))
		return
	}
	rows, problems := readRulesCSV(text)
	if len(problems) != 0 {
		finishRules(w, 400, nil, financeError(400, "CSV validation failed", problems))
		return
	}
	mode := "preview"
	if raw, present := data["mode"]; present {
		mode = str(raw)
	}
	if mode != "preview" && mode != "commit" {
		finishRules(w, 400, nil, fail(400, "mode must be 'preview' or 'commit'"))
		return
	}
	var result object
	err := s.withRules(r.Context(), id, func(set *ruleSet) error {
		merged := maps.Clone(set.rules)
		for _, row := range rows {
			merged[str(row["rule_id"])] = row
		}
		conflicts := ruleConflicts(slices.Collect(maps.Values(merged)))
		conflicting := make(map[string]bool)
		for _, conflict := range conflicts {
			for _, id := range conflict["rule_ids"].([]string) {
				conflicting[id] = true
			}
		}
		changes, held := []object{}, []object{}
		writes := make(map[string]object)
		created, updated := 0, 0
		for _, original := range rows {
			row := clone(original)
			key := str(row["rule_id"])
			if conflicting[key] && row["status"] == "active" {
				row["status"], row["review_reason"] = "review", "Conflicting rule assignment; held for review"
			}
			change := "unchanged"
			old := set.rules[key]
			if old == nil {
				change = "create"
				created++
			} else if !sameRule(old, row) {
				change = "update"
				updated++
			}
			entry := object{"rule_id": key, "status": row["status"], "change": change}
			if reason := str(row["review_reason"]); reason != "" {
				entry["action"], entry["reason"] = "held_for_review", reason
				held = append(held, entry)
			}
			changes = append(changes, entry)
			if mode == "commit" && (change != "unchanged" || row["review_reason"] != nil) {
				writes[key] = updatedRule(old, row, key, set.now)
			}
		}
		result = object{"valid": true, "mode": mode, "changes": changes, "held": held, "conflicts": conflicts, "rule_set_version": set.version}
		if mode == "preview" {
			result["would_be_version"] = set.version
			if len(changes) > 0 {
				result["would_be_version"] = set.version + 1
			}
		} else {
			result["committed"] = len(writes) > 0
			result["rule_set_version"] = set.record(writes, fmt.Sprintf("Imported rules: %d created, %d updated, %d held for review", created, updated, len(held)))
		}
		return nil
	})
	code := 200
	if flag(result["committed"]) {
		code = 201
	}
	finishRules(w, code, result, err)
}

func (s *server) rulesHistory(w http.ResponseWriter, r *http.Request, id identity) {
	var result object
	err := s.withRules(r.Context(), id, func(set *ruleSet) error {
		history, err := set.history(false)
		result = object{"history": history, "rule_set_version": set.version}
		return err
	})
	finishRules(w, 200, result, err)
}

func (s *server) rulesRestore(w http.ResponseWriter, r *http.Request, id identity) {
	version, err := strconv.Atoi(strings.TrimSpace(r.PathValue("version")))
	if err != nil {
		finishRules(w, 400, nil, fail(400, "Invalid history version"))
		return
	}
	var result object
	err = s.withRules(r.Context(), id, func(set *ruleSet) error {
		entry, err := set.tx.get(id.path() + ruleHistory + "/" + strconv.Itoa(version))
		if err != nil {
			return err
		}
		if entry == nil || array(entry["rules"]) == nil {
			return fail(404, "History version not found")
		}
		writes := make(map[string]object)
		restored := make(map[string]bool)
		for _, saved := range objects(entry["rules"]) {
			key := str(saved["rule_id"])
			if !ruleIDPattern.MatchString(key) {
				continue
			}
			restored[key] = true
			old := set.rules[key]
			if old == nil || !sameRule(old, ruleContent(saved)) {
				writes[key] = updatedRule(old, ruleContent(saved), key, set.now)
			}
		}
		for key, old := range set.rules {
			if !restored[key] && old["status"] != "deleted" {
				writes[key] = tombstoneRule(old, set.now)
			}
		}
		result = object{"restored_from": version, "changed_rule_ids": slices.Sorted(maps.Keys(writes)),
			"rule_set_version": set.record(writes, fmt.Sprintf("Restored rule set from version %d", version))}
		return nil
	})
	finishRules(w, 200, result, err)
}

func activeRules(rules []object) []object {
	result := []object{}
	for _, rule := range rules {
		kind, action := str(rule["type"]), str(rule["action"])
		if rule["scope"] == "janus" && rule["status"] == "active" && ruleEffects[action] != "" &&
			kind != "workflow" && (kind != "reporting" || action == "flag") {
			result = append(result, rule)
		}
	}
	slices.SortFunc(result, func(a, b object) int {
		i, _ := ruleInteger(a["priority"])
		j, _ := ruleInteger(b["priority"])
		if i != j {
			return j - i
		}
		return strings.Compare(str(a["rule_id"]), str(b["rule_id"]))
	})
	return result
}

func ruleConflicts(rules []object) []object {
	type condition struct {
		field, operator, value, effect string
		priority                       int
	}
	groups := make(map[condition][]object)
	for _, rule := range activeRules(rules) {
		priority, _ := ruleInteger(rule["priority"])
		key := condition{str(rule["field"]), str(rule["operator"]), strings.ToLower(strings.TrimSpace(str(rule["value"]))),
			ruleEffects[str(rule["action"])], priority}
		groups[key] = append(groups[key], rule)
	}
	result := []object{}
	for key, rules := range groups {
		outcomes := make(map[[2]string]bool)
		ids := []string{}
		for _, rule := range rules {
			outcomes[[2]string{str(rule["action"]), str(rule["action_value"])}] = true
			ids = append(ids, str(rule["rule_id"]))
		}
		if len(outcomes) > 1 {
			result = append(result, object{"field": key.field, "operator": key.operator, "value": key.value,
				"priority": key.priority, "rule_ids": ids})
		}
	}
	slices.SortFunc(result, func(a, b object) int { return slices.Compare(a["rule_ids"].([]string), b["rule_ids"].([]string)) })
	return result
}
