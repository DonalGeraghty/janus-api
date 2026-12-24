package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed assets/finance_agent.json
var financeAgentJSON []byte

var financeAgent = func() object {
	var contract object
	if err := json.Unmarshal(financeAgentJSON, &contract); err != nil {
		panic(err)
	}
	return contract
}()

const (
	financeToolRounds = 3
	financeToolCalls  = 6
	financeResultSize = 8000
	financeContext    = 24000
	financeChatTime   = 75 * time.Second
)

type financeToolCall struct {
	id        string
	name      string
	arguments any
}

type financeTurn struct {
	text         string
	calls        []financeToolCall
	continuation []object
}

func clip(text string, length int) string {
	if len(text) <= length {
		return text
	}
	index := 0
	for offset := range text {
		if index == length {
			return text[:offset]
		}
		index++
	}
	return text
}

func chatHistory(raw any) ([]object, error) {
	history := array(raw)
	if raw != nil && history == nil {
		return nil, fail(400, "history must be a list of {role, content} messages")
	}
	result := []object{}
	for _, entry := range history[max(0, len(history)-10):] {
		turn := obj(entry)
		role, text := str(turn["role"]), strings.TrimSpace(str(turn["content"]))
		if text != "" && (role == "user" || role == "assistant") {
			result = append(result, object{"role": role, "content": clip(text, 2000)})
		}
	}
	return result, nil
}

func (s *server) financeChat(w http.ResponseWriter, r *http.Request, id identity) {
	body, _ := readBody(r)
	message := str(body["message"])
	if strings.TrimSpace(message) == "" {
		failure(w, fail(400, "message must be non-empty text"), 400, "")
		return
	}
	if utf8.RuneCountInString(message) > 4000 {
		failure(w, fail(400, "message must be at most 4000 characters"), 400, "")
		return
	}
	history, err := chatHistory(body["history"])
	if err != nil {
		failure(w, err, 400, "")
		return
	}
	state, err := s.currentLedger(r.Context(), id)
	if err != nil {
		failure(w, err, 503, "Finance storage is unavailable")
		return
	}
	if state.snapshot == nil {
		aiFailure(w, "sync_required", str(syncRequired.body["message"]), 409)
		return
	}
	selection, credential, problem := s.selectedCredential(r.Context(), id)
	if problem != "" {
		aiFailure(w, problem, "Secure AI settings are unavailable.", 503)
		return
	}
	provider, model := str(selection["provider"]), str(selection["model"])
	if credential == nil {
		providerFailure(w, provider, "provider_key_required", "Connect your selected AI provider in Account to ask finance questions.", 409, false)
		return
	}
	key, err := s.decryptCredential(r.Context(), id, provider, credential)
	if err != nil {
		aiFailure(w, "credential_service_unavailable", credentialUnavailable+".", 503)
		return
	}
	result, err := s.runFinanceAgent(r.Context(), id, state, provider, model, key, strings.TrimSpace(message), history)
	if err != nil {
		var api *apiError
		if errors.As(err, &api) {
			failure(w, api, api.code, "")
			return
		}
		problem := providerProblem(err)
		messages := map[int]string{
			422: "Your provider key is no longer valid.", 403: "Your provider key does not allow this model.",
			402: "Your provider account needs billing or credit.", 429: "Your AI provider is busy. Try again shortly.",
			502: "Could not answer. Try again shortly.",
		}
		providerFailure(w, provider, problem.code, messages[problem.status], problem.status, false)
		return
	}
	success(w, 200, result)
}

func (s *server) runFinanceAgent(ctx context.Context, id identity, state cachedLedger, provider, model, key, message string, history []object) (object, error) {
	deadline := time.Now().Add(financeChatTime)
	today, snapshot := s.now(), state.snapshot
	stale := state.problem != ""
	queries := financeQueries{snapshot: snapshot, today: today, months: ledgerMonths(snapshot.rows)}
	for _, row := range snapshot.rows {
		if flag(obj(row["derived"])["review"]) {
			queries.provisional = true
			break
		}
	}
	overview, err := json.Marshal(queries.overview(stale))
	if err != nil {
		return nil, err
	}
	messages := append(slices.Clone(history), object{"role": "user", "content": "Ledger overview (DATA):\n" + string(overview) + "\n\nQuestion: " + message})
	queriesUsed, size := 0, 0
	sources := []object{}
	ensureCurrent := func() error {
		current, err := s.currentLedger(ctx, id)
		if err != nil {
			return err
		}
		if current.snapshot == nil || current.snapshot.id != snapshot.id || (current.problem != "") != stale {
			return financeError(409, "Your imported data changed while Minerva was checking. Ask again to use the latest version.", object{"code": "finance_data_changed"})
		}
		return nil
	}
	finish := func(answer string, limited bool) (object, error) {
		if err := ensureCurrent(); err != nil {
			return nil, err
		}
		return object{"answer": clip(answer, 8000), "meta": object{
			"snapshot_id": snapshot.id, "rule_set_version": 0, "fetched_at": snapshot.fetchedAt, "coverage": snapshot.coverage,
			"provider": provider, "model": model, "stale": stale, "privacy": financeAgent["privacy"], "agent": true,
			"sources": sources, "query_count": queriesUsed, "query_limit_reached": limited,
		}}, nil
	}
	for round := 0; round <= financeToolRounds; round++ {
		if err := ensureCurrent(); err != nil {
			return nil, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return finish("I reached the time limit while checking your ledger. Please narrow the question or try again.", true)
		}
		enabled := round < financeToolRounds && queriesUsed < financeToolCalls && size < financeContext
		turnContext, cancel := context.WithTimeout(ctx, min(remaining, 20*time.Second))
		turn, err := s.financeProviderTurn(turnContext, id, provider, model, key, messages, enabled)
		cancel()
		if err != nil {
			return nil, err
		}
		if err := ensureCurrent(); err != nil {
			return nil, err
		}
		if len(turn.calls) > 8 {
			return nil, errors.New("too many finance tool calls")
		}
		ids := make(map[string]bool)
		for _, call := range turn.calls {
			if call.id == "" || ids[call.id] {
				return nil, errors.New("invalid finance tool call")
			}
			ids[call.id] = true
		}
		if len(turn.calls) == 0 {
			if answer := strings.TrimSpace(turn.text); answer != "" {
				return finish(answer, !enabled)
			}
			return nil, errors.New("missing finance answer")
		}
		if !enabled {
			return finish("I reached the query limit before I could finish checking this answer. Please narrow the date range or ask one part at a time.", true)
		}
		messages = append(messages, turn.continuation...)
		var toolMessages []object
		for i, call := range turn.calls {
			if err := ensureCurrent(); err != nil {
				return nil, err
			}
			var encoded []byte
			if i >= 2 || queriesUsed >= financeToolCalls || size >= financeContext {
				encoded, _ = json.Marshal(object{"error": "query_limit", "message": "No further queries in this round. Answer from successful results or narrow the request."})
			} else {
				queriesUsed++
				result, source := queries.execute(call)
				encoded, err = json.Marshal(result)
				if err != nil {
					return nil, err
				}
				if len(encoded) > min(financeResultSize, financeContext-size) {
					encoded, _ = json.Marshal(object{"error": "result_too_large", "message": "This result is too large. Narrow the filters or use a smaller page. No partial totals were returned."})
				} else if source != nil {
					sources = append(sources, source)
				}
			}
			size += len(encoded)
			if size > financeContext {
				return finish("I reached the data limit while checking this answer. Please narrow the date range or filters.", true)
			}
			switch provider {
			case "openai":
				toolMessages = append(toolMessages, object{"type": "function_call_output", "call_id": call.id, "output": string(encoded)})
			case "anthropic":
				toolMessages = append(toolMessages, object{"type": "tool_result", "tool_use_id": call.id, "content": string(encoded)})
			case "mistral":
				toolMessages = append(toolMessages, object{"role": "tool", "tool_call_id": call.id, "name": call.name, "content": string(encoded)})
			}
		}
		if provider == "anthropic" {
			toolMessages = []object{{"role": "user", "content": toolMessages}}
		}
		messages = append(messages, toolMessages...)
	}
	return finish("I could not complete this check within the query limit. Please narrow the question.", true)
}

func (s *server) financeProviderTurn(ctx context.Context, id identity, provider, model, key string, messages []object, enabled bool) (financeTurn, error) {
	system := str(financeAgent["system"])
	withSystem := append([]object{{"role": "system", "content": system}}, messages...)
	tools := []object{}
	choice := "none"
	if enabled {
		choice = "auto"
	}
	for _, entry := range objects(financeAgent["tools"]) {
		switch provider {
		case "openai":
			tool := maps.Clone(entry)
			tool["type"], tool["strict"] = "function", false
			tools = append(tools, tool)
		case "anthropic":
			tools = append(tools, object{"name": entry["name"], "description": entry["description"], "input_schema": entry["parameters"]})
		case "mistral":
			tools = append(tools, object{"type": "function", "function": entry})
		}
	}
	var path string
	var body object
	switch provider {
	case "openai":
		path = "/responses"
		body = object{"model": model, "input": withSystem, "tools": tools, "tool_choice": choice, "max_output_tokens": 4000,
			"include": []string{"reasoning.encrypted_content"}, "safety_identifier": s.safetyID(id.email), "store": false}
	case "anthropic":
		path = "/messages"
		body = object{"model": model, "max_tokens": 4000, "system": system, "messages": messages, "tools": tools, "tool_choice": object{"type": choice}}
	case "mistral":
		path = "/chat/completions"
		body = object{"model": model, "messages": withSystem, "tools": tools, "tool_choice": choice,
			"max_tokens": 4000, "parallel_tool_calls": false, "temperature": 0}
	}
	response, _, err := s.providerRequest(ctx, provider, key, path, body)
	if err != nil {
		return financeTurn{}, err
	}
	turn := financeTurn{text: providerText(provider, response)}
	switch provider {
	case "openai":
		if response["status"] == "incomplete" {
			return financeTurn{}, errors.New("finance response incomplete")
		}
		turn.continuation = objects(response["output"])
		for _, item := range turn.continuation {
			if item["type"] == "function_call" {
				turn.calls = append(turn.calls, financeToolCall{str(item["call_id"]), str(item["name"]), item["arguments"]})
			}
		}
	case "anthropic":
		if response["stop_reason"] == "refusal" || response["stop_reason"] == "max_tokens" {
			return financeTurn{}, errors.New("finance response incomplete")
		}
		turn.continuation = []object{{"role": "assistant", "content": response["content"]}}
		for _, item := range objects(response["content"]) {
			if item["type"] == "tool_use" {
				turn.calls = append(turn.calls, financeToolCall{str(item["id"]), str(item["name"]), item["input"]})
			}
		}
	case "mistral":
		choices := objects(response["choices"])
		if len(choices) == 0 || choices[0]["finish_reason"] == "length" {
			return financeTurn{}, errors.New("finance response incomplete")
		}
		message := obj(choices[0]["message"])
		turn.continuation = []object{message}
		for _, item := range objects(message["tool_calls"]) {
			function := obj(item["function"])
			turn.calls = append(turn.calls, financeToolCall{str(item["id"]), str(function["name"]), function["arguments"]})
		}
	}
	return turn, nil
}

type financeQueries struct {
	snapshot    *ledgerSnapshot
	today       time.Time
	months      []string
	provisional bool
}

func (q financeQueries) overview(stale bool) object {
	today := habitDay(q.today, dublin)
	month := today.Format(monthLayout)
	current := agentTotals(q.selectRows(period{month, month}, "", ""))
	current["start"], current["end"], current["has_recorded_rows"] = month, month, slices.Contains(q.months, month)
	return object{"today": today.Format(dateLayout), "timezone": dublin, "currency": "EUR",
		"coverage":    object{"first_month": q.snapshot.coverage["first_month"], "last_month": q.snapshot.coverage["last_month"]},
		"snapshot_id": q.snapshot.id, "rule_set_version": 0, "imported_at": q.snapshot.fetchedAt, "stale": stale,
		"provisional": q.provisional, "this_month": current, "warning_count": len(q.snapshot.warnings)}
}

func agentGroup(row object, field string) string {
	if field == "category" {
		if name := str(obj(row["derived"])["category"]); name != "" {
			return name
		}
		return "Uncategorised"
	}
	if name := str(row["merchant"]); name != "" {
		return name
	}
	return "Unknown"
}

func (q financeQueries) selectRows(months period, category, merchant string) []object {
	rows := []object{}
	category, merchant = caseFold.String(category), caseFold.String(merchant)
	for _, row := range q.snapshot.rows {
		if months.contains(row) && !flag(obj(row["derived"])["excluded"]) &&
			(category == "" || caseFold.String(agentGroup(row, "category")) == category) &&
			(merchant == "" || caseFold.String(agentGroup(row, "merchant")) == merchant) {
			rows = append(rows, row)
		}
	}
	return rows
}

func agentTotals(rows []object) object {
	total := ledgerTotals(rows)
	return object{
		"income_eur": total["income"], "gross_spending_eur": money(decimalValue(total["spending"]).Neg()),
		"spending_signed_eur": total["spending"], "refunds_eur": total["refunds"], "transfers_signed_eur": total["transfers"],
		"investment_signed_eur": total["investment"], "net_eur": total["net"], "transaction_count": total["rows"],
	}
}

var agentLabels = map[string]string{
	"get_financial_totals": "Financial totals", "get_spending_breakdown": "Spending breakdown",
	"get_monthly_cashflow": "Monthly cash flow", "find_transactions": "Matching transactions",
	"compare_spending": "Spending comparison", "get_financial_status": "Financial status",
}

var invalidToolArgs = object{
	"error":   "invalid_arguments",
	"message": "Use the tool schema. Supply either a period or valid ordered start/end months. No account identifiers or arbitrary fields are accepted.",
}

func (q financeQueries) execute(call financeToolCall) (object, object) {
	label := agentLabels[call.name]
	if label == "" {
		return object{"error": "unknown_tool", "message": "Choose a listed read-only finance tool."}, nil
	}
	args := obj(call.arguments)
	if raw, ok := call.arguments.(string); ok {
		if len(raw) > financeResultSize {
			return invalidToolArgs, nil
		}
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&args); err != nil || !json.Valid([]byte(raw)) {
			return invalidToolArgs, nil
		}
	}
	if args == nil {
		return invalidToolArgs, nil
	}
	if call.name == "get_financial_status" {
		topic := str(args["topic"])
		topicLabels := map[string]string{"net_worth": "Net worth", "sinking_funds": "Sinking funds", "rules": "Financial rules"}
		if len(args) != 1 || topicLabels[topic] == "" {
			return invalidToolArgs, nil
		}
		return q.status(topic), object{"label": topicLabels[topic]}
	}
	options, ok := agentOptions(call.name, args, q.today)
	if !ok {
		return invalidToolArgs, nil
	}
	rows := q.selectRows(options.period, options.category, options.merchant)
	effective := options.period
	if effective.start == "" && len(q.months) != 0 {
		effective = period{q.months[0], q.months[len(q.months)-1]}
	}
	gaps := q.gaps(effective)
	envelope := object{"period": effective.public(),
		"filters":       object{"category": nullable(options.category), "merchant": nullable(options.merchant)},
		"known_filters": object{"category": q.knows("category", options.category), "merchant": q.knows("merchant", options.merchant)},
		"currency":      "EUR", "provisional": q.provisional, "missing_months": gaps[:min(12, len(gaps))], "missing_month_count": len(gaps),
		"note": "Gross spending is positive; spending_signed_eur is signed. Refunds are separate. Missing months are not zero activity.",
	}
	source := object{"label": label, "period": envelope["period"], "category": nullable(options.category), "merchant": nullable(options.merchant)}
	switch call.name {
	case "get_financial_totals":
		envelope["totals"] = agentTotals(rows)
	case "compare_spending":
		current, other := agentTotals(rows), agentTotals(q.selectRows(options.comparison, options.category, options.merchant))
		otherGaps := q.gaps(options.comparison)
		source["comparison_period"] = options.comparison.public()
		change := object{}
		for key, value := range current {
			if strings.HasSuffix(key, "_eur") {
				change[key] = money(decimalValue(value).Sub(decimalValue(other[key])))
			}
		}
		envelope["totals"], envelope["change_eur"] = current, change
		envelope["comparison"] = object{"period": source["comparison_period"], "totals": other,
			"missing_months": otherGaps[:min(12, len(otherGaps))], "missing_month_count": len(otherGaps)}
	default:
		page, size := agentPage(call.name, options, rows)
		source["returned_rows"] = len(page)
		envelope["total_rows"], envelope["rows"], envelope["offset"], envelope["next_offset"] = size, page, options.offset, nil
		next := options.offset + len(page)
		envelope["truncated"] = options.offset > 0 || next < size
		if next < size {
			envelope["next_offset"] = next
		}
	}
	return envelope, source
}

type financeQueryOptions struct {
	period, comparison                     period
	category, merchant, group, kind, query string
	offset, limit                          int
}

func agentOptions(name string, args object, today time.Time) (financeQueryOptions, bool) {
	options := financeQueryOptions{group: "category", limit: 15}
	allowed := []string{"period", "start", "end", "category", "merchant"}
	var maximum int
	switch name {
	case "get_spending_breakdown", "get_monthly_cashflow":
		allowed = append(allowed, "group_by", "offset", "limit")
		maximum = 20
	case "find_transactions":
		allowed = append(allowed, "type", "search", "offset", "limit")
		maximum, options.limit = 15, 10
	case "compare_spending":
		allowed = append(allowed, "compare_start", "compare_end")
	}
	if !keysAllowed(args, allowed...) {
		return options, false
	}
	for _, field := range []string{"period", "start", "end", "category", "merchant", "group_by", "type", "search", "compare_start", "compare_end"} {
		if args[field] != nil {
			text, ok := args[field].(string)
			if !ok || !textBetween(strings.TrimSpace(text), 1, 120) {
				return options, false
			}
			args[field] = strings.TrimSpace(text)
		}
	}
	options.category, options.merchant, options.kind, options.query = str(args["category"]), str(args["merchant"]), str(args["type"]), str(args["search"])
	if options.kind != "" && options.kind != "Transfer" && budgetType(options.kind) == "" {
		return options, false
	}
	if value, present := args["group_by"]; present {
		options.group = str(value)
		if options.group != "category" && options.group != "merchant" {
			return options, false
		}
	}
	for name, bounds := range map[string]struct {
		target   *int
		min, max int
	}{"limit": {&options.limit, 1, maximum}, "offset": {&options.offset, 0, 20000}} {
		if value, present := args[name]; present {
			n, ok := integer(value)
			if !ok || n < bounds.min || n > bounds.max {
				return options, false
			}
			*bounds.target = n
		}
	}
	ptr := func(field string) *string {
		if text, ok := args[field].(string); ok {
			return &text
		}
		return nil
	}
	var err error
	options.period, err = resolvePeriod(ptr("period"), ptr("start"), ptr("end"), today)
	if err != nil || !agentPeriodLength(options.period) {
		return options, false
	}
	if name == "compare_spending" {
		if args["compare_start"] == nil || args["compare_end"] == nil {
			return options, false
		}
		options.comparison, err = resolvePeriod(nil, ptr("compare_start"), ptr("compare_end"), today)
		if err != nil || !agentPeriodLength(options.comparison) {
			return options, false
		}
	}
	return options, true
}

func agentPeriodLength(months period) bool {
	if months.start == "" {
		return true
	}
	startYear, _ := strconv.Atoi(months.start[:4])
	endYear, _ := strconv.Atoi(months.end[:4])
	startMonth, _ := strconv.Atoi(months.start[5:])
	endMonth, _ := strconv.Atoi(months.end[5:])
	return (endYear-startYear)*12+endMonth-startMonth <= 239
}

func (q financeQueries) gaps(months period) []string {
	return slices.DeleteFunc(months.months(), func(month string) bool { _, found := slices.BinarySearch(q.months, month); return found })
}

func (q financeQueries) knows(field, value string) bool {
	value = caseFold.String(value)
	return value == "" || slices.ContainsFunc(q.snapshot.rows, func(row object) bool {
		return caseFold.String(agentGroup(row, field)) == value
	})
}

func (q financeQueries) status(topic string) object {
	result := object{"currency": "EUR", "provisional": q.provisional}
	switch topic {
	case "rules":
		result["source"], result["message"] = "ledger", "Rules are applied at transaction entry and reconciliation, not reporting."
	case "sinking_funds":
		result["status"] = ledgerSinkingStatus()
	case "net_worth":
		worth := netWorth(q.snapshot.grid)
		if flag(worth["available"]) {
			history := objects(worth["history"])
			result["available"], result["latest"], result["history"] = true, worth["latest"], history[max(0, len(history)-6):]
		} else {
			maps.Copy(result, worth)
		}
	}
	return result
}

func agentPage(name string, options financeQueryOptions, rows []object) ([]object, int) {
	matches := []object{}
	if name == "find_transactions" {
		search := caseFold.String(options.query)
		for _, row := range rows {
			if (options.kind == "" || obj(row["derived"])["type"] == options.kind) &&
				(search == "" || strings.Contains(caseFold.String(str(row["merchant"])+" "+str(row["description"])+" "+str(row["transaction_id"])), search)) {
				matches = append(matches, row)
			}
		}
		slices.SortStableFunc(matches, func(a, b object) int { return -compareLedgerRows(a, b, "date") })
	} else {
		groups := make(map[string][]object)
		for _, row := range rows {
			key := agentGroup(row, options.group)
			if name == "get_monthly_cashflow" {
				key = str(row["month"])
			}
			groups[key] = append(groups[key], row)
		}
		for key, rows := range groups {
			item := agentTotals(rows)
			item["name"] = key
			matches = append(matches, item)
		}
		slices.SortFunc(matches, func(a, b object) int {
			if name != "get_monthly_cashflow" {
				if value := decimalValue(b["gross_spending_eur"]).Cmp(decimalValue(a["gross_spending_eur"])); value != 0 {
					return value
				}
			}
			return strings.Compare(str(a["name"]), str(b["name"]))
		})
	}
	first := min(options.offset, len(matches))
	page := matches[first:min(first+options.limit, len(matches))]
	if name == "find_transactions" {
		result := make([]object, 0, len(page))
		for _, row := range page {
			d := obj(row["derived"])
			result = append(result, object{"date": row["date"], "transaction_id": clip(str(row["transaction_id"]), 80),
				"merchant": clip(str(row["merchant"]), 120), "description": clip(str(row["description"]), 160),
				"category": d["category"], "type": d["type"], "amount_eur": d["effective_budget_amount_eur"]})
		}
		page = result
	}
	return page, len(matches)
}
