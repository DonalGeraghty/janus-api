package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/oauth2"
	"google.golang.org/api/impersonate"
)

const financeSettingsPath = "/finance_settings/settings"
const financePrivatePath = "/private/finance"
const financeApproval = "finance_service_account_approval"
const financePurpose = "google_sheets_read_only"
const financeNotConnected = "Connect your Google Sheets workbook first."

var workbookPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{10,128}$`)
var workbookLinkPattern = regexp.MustCompile(`^/spreadsheets/d/([A-Za-z0-9_-]+)(?:/|$)`)
var readerPattern = regexp.MustCompile(`^[a-z0-9-]+@[a-z0-9-]+\.iam\.gserviceaccount\.com$`)

type financeState struct {
	mu       sync.RWMutex
	accounts map[string]cachedLedger
	locks    sync.Map
	readerMu sync.Mutex
	reader   string
	token    *oauth2.Token
}

type connectionBinding struct {
	accountID string
	workbook  string
	id        string
	mode      string
	reader    string
}

type cachedLedger struct {
	binding  connectionBinding
	snapshot *ledgerSnapshot
	attempt  string
	problem  string
}

type ledgerSnapshot struct {
	id        string
	fetchedAt string
	rows      []object
	grid      [][]any
	warnings  []string
	coverage  object
	source    string
}

func financeError(code int, message string, details any) *apiError {
	err := fail(code, message)
	if details != nil {
		err.body["details"] = details
		if name := str(obj(details)["code"]); name != "" {
			err.body["error"], err.body["message"] = name, message
		}
	}
	return err
}

func (s *server) financeRoutes(mux *http.ServeMux) {
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		mux.HandleFunc(method+" /api/finance/connection", s.financeProtected(s.financeConnection))
	}
	mux.HandleFunc("POST /api/finance/sync", s.financeProtected(s.financeSync))
	mux.HandleFunc("GET /api/finance/sync/status", s.financeProtected(s.financeSyncStatus))
	mux.HandleFunc("POST /api/finance/chat", s.financeProtected(s.financeChat))
	for _, endpoint := range []string{"transactions", "summary", "cashflow", "categories", "merchants", "trends", "net-worth", "sinking-funds"} {
		mux.HandleFunc("GET /api/finance/"+endpoint, s.financeProtected(s.financeReport))
	}
}

func (s *server) financeProtected(endpoint authenticatedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
		if r.ContentLength > 256<<10 {
			failure(w, fail(413, "Request body is too large"), 413, "")
			return
		}
		id, _, err := s.authenticate(r)
		if err != nil {
			aiFailure(w, "unauthorized", "Sign in to continue.", 401)
			return
		}
		if r.URL.Path != "/api/finance/connection" {
			connection, _, err := s.financeConnectionData(r.Context(), id)
			if err != nil {
				failure(w, err, 503, "Finance storage is unavailable")
				return
			}
			if !flag(connection["connected"]) {
				aiFailure(w, "finance_not_connected", financeNotConnected, 403)
				return
			}
		}
		endpoint(w, r, id)
	}
}

func readerEmail() string {
	email := strings.TrimSpace(os.Getenv("FINANCE_SHEETS_SERVICE_ACCOUNT"))
	if readerPattern.MatchString(email) {
		return email
	}
	return ""
}

func normalizeWorkbook(value any) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", fail(400, "Supply a Google Sheets link or workbook ID.")
	}
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "https://") {
		address, err := url.Parse(text)
		if err != nil || address.Host != "docs.google.com" || address.User != nil {
			return "", fail(400, "Supply a docs.google.com spreadsheet link.")
		}
		match := workbookLinkPattern.FindStringSubmatch(address.Path)
		if match == nil {
			return "", fail(400, "Supply a docs.google.com spreadsheet link.")
		}
		text = match[1]
	}
	if !workbookPattern.MatchString(text) {
		return "", fail(400, "Supply a valid Google Sheets link or workbook ID.")
	}
	return text, nil
}

func financeConnectionStatus(settings object, id identity, connected bool) object {
	connection := obj(settings["finance_connection"])
	approval := obj(settings[financeApproval])
	var approved any
	if approval["account_id"] == id.id {
		approved = approval["workbook_id"]
	}
	reader := readerEmail()
	mode := connection["mode"]
	if mode == "service_account" {
		connected = connected && str(approved) != "" && approved == connection["workbook_id"] &&
			connection["account_id"] == id.id && reader != ""
	}
	connectionID := connection["connection_id"]
	if str(connectionID) == "" {
		connectionID = connection["updated_at"]
	}
	var lastFour any
	if connected {
		lastFour = connection["last_four"]
		if mode == nil {
			mode = "access_token"
		}
	}
	return object{
		"connected": connected, "workbook_id": connection["workbook_id"], "last_four": lastFour, "mode": mode,
		"connection_id": connectionID, "account_id": id.id, "service_account_email": nullable(reader),
		"approved_workbook_id": approved, "service_account_ready": str(approved) != "" && reader != "",
		"purpose": financePurpose, "updated_at": connection["updated_at"],
	}
}

func (s *server) financeConnectionData(ctx context.Context, id identity) (object, object, error) {
	var result, credential object
	err := s.account(ctx, id, func(tx *transaction, _ object) error {
		settings, err := tx.get(id.path() + financeSettingsPath)
		if err != nil {
			return err
		}
		credential, err = tx.get(id.path() + financePrivatePath)
		if err == nil {
			result = financeConnectionStatus(settings, id, credential != nil)
		}
		return err
	})
	return result, credential, err
}

func (s *server) financeConnection(w http.ResponseWriter, r *http.Request, id identity) {
	var result object
	var err error
	switch r.Method {
	case http.MethodGet:
		result, _, err = s.financeConnectionData(r.Context(), id)
	case http.MethodPut:
		data, ok := readBody(r)
		if !ok {
			err = fail(400, "Supply a connection object.")
		} else {
			result, err = s.connectWorkbook(r.Context(), id, data)
		}
	case http.MethodDelete:
		result, err = s.saveFinanceConnection(r.Context(), id, "", "", "", "")
	}
	if err != nil {
		failure(w, err, 503, "Finance storage is unavailable")
		return
	}
	success(w, 200, object{"connection": result})
}

func (s *server) connectWorkbook(ctx context.Context, id identity, data object) (object, error) {
	mode := str(data["mode"])
	if _, present := data["mode"]; !present {
		mode = "service_account"
		if _, legacy := data["access_token"]; legacy {
			mode = "access_token"
		}
	}
	switch mode {
	case "access_token":
		key := str(data["access_token"])
		if !textBetween(key, 20, 2048) || strings.ContainsFunc(key, unicode.IsSpace) {
			return nil, &apiError{400, object{"status": "error", "error": "invalid_access_token",
				"message": "Supply a Google OAuth access token (no spaces, 20-2048 characters)."}}
		}
		workbook := strings.TrimSpace(str(data["workbook_id"]))
		if !workbookPattern.MatchString(workbook) {
			return nil, &apiError{400, object{"status": "error", "error": "invalid_workbook_id",
				"message": "Supply the Google Sheets workbook ID of your finance workbook."}}
		}
		ciphertext, err := s.cloud.credential(ctx, id.email, "google", 2, key, true)
		if err != nil {
			return nil, &apiError{503, object{"status": "error", "error": "credential_service_unavailable",
				"message": credentialUnavailable + "."}}
		}
		runes := []rune(key)
		return s.saveFinanceConnection(ctx, id, mode, workbook, ciphertext, string(runes[len(runes)-4:]))
	case "service_account":
		workbook, err := normalizeWorkbook(data["workbook_id"])
		if err != nil {
			return nil, err
		}
		connection, _, err := s.financeConnectionData(ctx, id)
		if err != nil {
			return nil, err
		}
		if readerEmail() == "" {
			return nil, fail(503, "The Google Sheets reader has not been configured.")
		}
		if connection["approved_workbook_id"] != workbook {
			return nil, fail(403, "This workbook is not approved for your Janus account.")
		}
		token, err := s.sheetsReaderToken(ctx)
		if err != nil {
			return nil, err
		}
		grid, err := s.fetchSheet(ctx, workbook, "'combined data'!A1:Q1", token)
		if err != nil {
			if problem := new(sheetsError); errors.As(err, &problem) && (problem.code == "sheets_reconnect_required" || problem.code == "workbook_not_found") {
				return nil, financeError(403, "Share the approved workbook with the reader email as Viewer, then try again.", object{"code": "workbook_not_shared"})
			}
			return nil, fail(502, "Google Sheets could not be reached. Your existing connection is unchanged.")
		}
		_, _, problems := parseLedger(grid[:min(1, len(grid))])
		if len(problems) > 0 {
			return nil, financeError(422, "The workbook's combined data tab has an invalid header.", problems)
		}
		return s.saveFinanceConnection(ctx, id, mode, workbook, "", "")
	default:
		return nil, fail(400, "Unsupported connection mode.")
	}
}

func (s *server) saveFinanceConnection(ctx context.Context, id identity, mode, workbook, ciphertext, lastFour string) (object, error) {
	settingsPath, credentialPath := id.path()+financeSettingsPath, id.path()+financePrivatePath
	now, connectionID := iso(s.now().UTC()), newID()
	var result object
	err := s.account(ctx, id, func(tx *transaction, _ object) error {
		settings, err := tx.get(settingsPath)
		if err != nil {
			return err
		}
		if settings == nil {
			settings = object{}
		}
		connection := obj(settings["finance_connection"])
		if connection == nil {
			connection = object{}
		}
		if mode == "" {
			tx.remove(credentialPath)
		} else {
			var credential object
			if mode == "service_account" {
				approval := obj(settings[financeApproval])
				if approval["account_id"] != id.id || approval["workbook_id"] != workbook {
					return fail(403, "This workbook is not approved for your Janus account.")
				}
				credential = object{"mode": mode, "account_id": id.id, "connection_id": connectionID, "workbook_id": workbook, "updated_at": now}
			} else {
				credential = object{"mode": mode, "provider": "google", "purpose": financePurpose, "ciphertext": ciphertext,
					"last_four": lastFour, "encryption_version": 2, "aad_version": 2, "created_at": now, "updated_at": now}
			}
			tx.set(credentialPath, credential)
			connection["workbook_id"], connection["mode"] = workbook, mode
			connection["connection_id"], connection["account_id"] = connectionID, id.id
		}
		if _, exists := connection["workbook_id"]; !exists {
			connection["workbook_id"] = nil
		}
		connection["connected"], connection["last_four"], connection["updated_at"] = mode != "", nullable(lastFour), now
		settings["finance_connection"], settings["updated_at"] = connection, now
		tx.set(settingsPath, settings)
		result = financeConnectionStatus(settings, id, mode != "")
		return nil
	})
	if err == nil {
		s.finance.mu.Lock()
		if current := s.finance.accounts[id.email]; current.binding != bindingFor(result) || !flag(result["connected"]) {
			delete(s.finance.accounts, id.email)
		}
		s.finance.mu.Unlock()
	}
	return result, err
}

func (s *server) sheetsReaderToken(ctx context.Context) (string, error) {
	reader := readerEmail()
	if reader == "" {
		return "", fail(503, "The Google Sheets reader has not been configured.")
	}
	s.finance.readerMu.Lock()
	defer s.finance.readerMu.Unlock()
	if s.finance.reader == reader && s.finance.token.Valid() {
		return s.finance.token.AccessToken, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	source, err := impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
		TargetPrincipal: reader, Scopes: []string{"https://www.googleapis.com/auth/spreadsheets.readonly"}, Lifetime: time.Hour,
	})
	if err == nil {
		var token *oauth2.Token
		if token, err = source.Token(); err == nil && token.Valid() {
			s.finance.reader, s.finance.token = reader, token
			return token.AccessToken, nil
		}
	}
	return "", fail(503, "The Google Sheets reader could not authenticate. Check its cloud permissions.")
}

type sheetsError struct {
	code   string
	status int
}

func (e *sheetsError) Error() string { return e.code }

var sheetsMessages = map[string]string{
	"sheets_reconnect_required": "Google Sheets access was rejected. Check workbook sharing in Account, or reconnect a legacy token connection.",
	"workbook_not_found":        "The finance workbook was not found or is not shared with the token's account.",
	"sheets_upstream_error":     "Google Sheets returned an error. Last good data is retained.",
	"sheets_unreachable":        "Google Sheets is unreachable. Last good data is retained.",
	"sheets_bad_response":       "Google Sheets returned an unexpected response. Last good data is retained.",
	"sheets_not_configured":     "Connect your Google Sheets workbook in Account first.",
}

func (s *server) fetchSheet(ctx context.Context, workbook, sheetRange, token string) ([][]any, error) {
	if s.demo {
		if workbook == demoWorkbook && token == "synthetic-demo-token" {
			ledger, worth := demoGrids(s.now())
			switch sheetRange {
			case ledgerRange:
				return ledger, nil
			case snapshotRange:
				return worth, nil
			}
		}
		return nil, &sheetsError{"workbook_not_found", 404}
	}
	if workbook == "" || token == "" {
		return nil, &sheetsError{"sheets_not_configured", 409}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	address := "https://sheets.googleapis.com/v4/spreadsheets/" + url.PathEscape(workbook) +
		"/values/" + url.PathEscape(sheetRange) + "?valueRenderOption=UNFORMATTED_VALUE&majorDimension=ROWS"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, &sheetsError{"sheets_unreachable", 502}
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	response, err := s.http.Do(request)
	if err != nil {
		return nil, &sheetsError{"sheets_unreachable", 502}
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case 200:
	case 401, 403:
		return nil, &sheetsError{"sheets_reconnect_required", 409}
	case 404:
		return nil, &sheetsError{"workbook_not_found", 404}
	default:
		return nil, &sheetsError{"sheets_upstream_error", 502}
	}
	var payload struct {
		Values [][]any `json:"values"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 64<<20))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, &sheetsError{"sheets_unreachable", 502}
	}
	if payload.Values == nil {
		return nil, &sheetsError{"sheets_bad_response", 502}
	}
	return payload.Values, nil
}

func bindingFor(connection object) connectionBinding {
	binding := connectionBinding{
		accountID: str(connection["account_id"]), workbook: str(connection["workbook_id"]),
		id: str(connection["connection_id"]), mode: str(connection["mode"]),
	}
	if binding.mode == "service_account" {
		binding.reader = str(connection["service_account_email"])
	}
	return binding
}

func (s *server) currentLedger(ctx context.Context, id identity) (cachedLedger, error) {
	connection, _, err := s.financeConnectionData(ctx, id)
	if err != nil {
		return cachedLedger{}, err
	}
	s.finance.mu.RLock()
	defer s.finance.mu.RUnlock()
	saved := s.finance.accounts[id.email]
	if !flag(connection["connected"]) || saved.binding != bindingFor(connection) {
		return cachedLedger{}, nil
	}
	return saved, nil
}

func (s *server) financeSheetToken(ctx context.Context, id identity, binding connectionBinding, data object) (string, error) {
	if s.demo && id.email == demoEmail && binding.workbook == demoWorkbook {
		return "synthetic-demo-token", nil
	}
	if binding.mode == "service_account" {
		if data["account_id"] != id.id || data["workbook_id"] != binding.workbook || data["connection_id"] != binding.id {
			return "", fail(401, "Account is unavailable")
		}
		return s.sheetsReaderToken(ctx)
	}
	if str(data["ciphertext"]) == "" {
		return "", fail(403, "Connect your Google Sheets workbook in Account first.")
	}
	provider := str(data["provider"])
	if provider == "" {
		provider = "google"
	}
	key, err := s.decryptCredential(ctx, id, provider, data)
	if err != nil {
		return "", fail(503, credentialUnavailable+".")
	}
	return key, nil
}

func (s *server) syncLedger(ctx context.Context, id identity) (object, error) {
	guard, _ := s.finance.locks.LoadOrStore(id.email, make(chan struct{}, 1))
	lock := guard.(chan struct{})
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	connection, credential, err := s.financeConnectionData(ctx, id)
	if err != nil {
		return nil, err
	}
	binding := bindingFor(connection)
	if !flag(connection["connected"]) || binding.workbook == "" {
		return nil, fail(403, "Connect your Google Sheets workbook in Account first.")
	}
	s.finance.mu.Lock()
	if s.finance.accounts == nil {
		s.finance.accounts = make(map[string]cachedLedger)
	}
	state := s.finance.accounts[id.email]
	if state.binding != binding {
		state = cachedLedger{binding: binding}
	}
	state.attempt = iso(s.now().UTC())
	s.finance.accounts[id.email] = state
	s.finance.mu.Unlock()
	recordError := func(code string, err error) (object, error) {
		s.finance.mu.Lock()
		current := s.finance.accounts[id.email]
		if current.binding == binding {
			current.problem = code
			s.finance.accounts[id.email] = current
		}
		s.finance.mu.Unlock()
		return nil, err
	}
	token, err := s.financeSheetToken(ctx, id, binding, credential)
	if err != nil {
		return recordError("sheets_authentication_failed", err)
	}
	values, err := s.fetchSheet(ctx, binding.workbook, ledgerRange, token)
	if err != nil {
		var problem *sheetsError
		if errors.As(err, &problem) {
			return recordError(problem.code, financeError(problem.status, sheetsMessages[problem.code], object{"code": problem.code}))
		}
		return recordError("sheets_upstream_error", err)
	}
	rows, warnings, problems := parseLedger(values)
	if len(problems) > 0 {
		return recordError("validation_failed", financeError(422, "Ledger validation failed; last good data is retained.", problems))
	}
	grid, err := s.fetchSheet(ctx, binding.workbook, snapshotRange, token)
	if err != nil {
		warnings = append(warnings, "snapshot tab unavailable; net worth will report an explicit unavailable state")
	}
	fetchedAt := iso(s.now().UTC())
	source := "google_sheets"
	if s.demo {
		source = "local_demo"
	}
	snapshot := &ledgerSnapshot{newID(), fetchedAt, ledgerRows(rows), grid, warnings, ledgerCoverage(rows, fetchedAt), source}
	current, _, err := s.financeConnectionData(ctx, id)
	if err != nil || !flag(current["connected"]) || bindingFor(current) != binding {
		return nil, financeError(409, "The workbook connection changed during import. Try again.", object{"code": "finance_connection_changed"})
	}
	s.finance.mu.Lock()
	defer s.finance.mu.Unlock()
	if s.finance.accounts[id.email].binding != binding {
		return nil, financeError(409, "The workbook connection changed during import. Try again.", object{"code": "finance_connection_changed"})
	}
	state.snapshot, state.problem = snapshot, ""
	s.finance.accounts[id.email] = state
	result := snapshot.meta()
	result["workbook_id"], result["row_count"], result["warning_count"], result["stale"] = binding.workbook, len(rows), len(warnings), false
	return result, nil
}

func (snapshot *ledgerSnapshot) meta() object {
	return object{
		"snapshot_id": snapshot.id, "rule_set_version": 0, "source": snapshot.source,
		"fetched_at": snapshot.fetchedAt, "coverage": snapshot.coverage, "warnings": snapshot.warnings[:min(len(snapshot.warnings), 50)],
	}
}

func (s *server) financeSync(w http.ResponseWriter, r *http.Request, id identity) {
	result, err := s.syncLedger(r.Context(), id)
	if err != nil {
		failure(w, err, 503, "Finance storage is unavailable")
		return
	}
	success(w, 201, object{"sync": result})
}

func (s *server) financeSyncStatus(w http.ResponseWriter, r *http.Request, id identity) {
	state, err := s.currentLedger(r.Context(), id)
	if err != nil {
		failure(w, err, 503, "Finance storage is unavailable")
		return
	}
	snapshot := state.snapshot
	result := object{"last_success_at": nil, "last_attempt_at": nullable(state.attempt), "snapshot_id": nil,
		"stale": snapshot != nil && state.problem != "", "error": nullable(state.problem), "row_count": 0,
		"coverage": nil, "sync_required": snapshot == nil, "rule_set_version": 0}
	if snapshot != nil {
		result["last_success_at"], result["snapshot_id"], result["coverage"], result["row_count"] =
			snapshot.fetchedAt, snapshot.id, snapshot.coverage, len(snapshot.rows)
	}
	success(w, 200, object{"sync": result})
}

func queryString(query url.Values, key string) *string {
	if query.Has(key) {
		value := query.Get(key)
		return &value
	}
	return nil
}

func queryInt(query url.Values, key string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(query.Get(key)))
	if err != nil {
		return fallback
	}
	return value
}

func ledgerTransactions(rows []object, months period, args url.Values) (object, error) {
	sortBy := "date"
	if args.Has("sort") {
		sortBy = args.Get("sort")
	}
	if !slices.Contains([]string{"date", "amount_eur", "row", "month"}, sortBy) {
		return nil, fail(400, "sort must be one of date, amount_eur, row, month")
	}
	limit, offset := queryInt(args, "limit", 50), queryInt(args, "offset", 0)
	if limit < 1 || limit > 200 || offset < 0 {
		return nil, fail(400, "limit must be 1-200 and offset at least 0")
	}
	search := strings.ToLower(strings.TrimSpace(args.Get("search")))
	result := []object{}
	for _, row := range rows {
		if !months.contains(row) || (args.Get("month") != "" && args.Get("month") != row["month"]) {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(str(row["description"])+" "+str(row["merchant"])+" "+str(row["transaction_id"])), search) {
			continue
		}
		matches := true
		for _, field := range []string{"type", "category", "merchant", "account"} {
			actual := str(obj(row["derived"])[field])
			if actual == "" {
				actual = str(row[field])
			}
			if wanted := args.Get(field); wanted != "" && wanted != actual {
				matches = false
				break
			}
		}
		if matches {
			result = append(result, row)
		}
	}
	reverse := args.Get("order") == "desc"
	slices.SortStableFunc(result, func(a, b object) int {
		cmp := compareLedgerRows(a, b, sortBy)
		if reverse {
			return -cmp
		}
		return cmp
	})
	first := min(offset, len(result))
	return object{"period": months.public(), "total": len(result), "transactions": result[first:min(first+limit, len(result))]}, nil
}

var syncRequired = financeError(409, "Sync the ledger first (POST /api/finance/sync).", object{"code": "sync_required"})

func (s *server) financeReport(w http.ResponseWriter, r *http.Request, id identity) {
	state, err := s.currentLedger(r.Context(), id)
	if err != nil {
		failure(w, err, 503, "Finance storage is unavailable")
		return
	}
	if state.snapshot == nil {
		failure(w, syncRequired, 409, "")
		return
	}
	snapshot := state.snapshot
	path := strings.TrimPrefix(r.URL.Path, "/api/finance/")
	result := object{"meta": snapshot.meta()}
	switch path {
	case "net-worth":
		result["net_worth"] = netWorth(snapshot.grid)
	case "sinking-funds":
		result["sinking_funds"] = ledgerSinkingStatus()
	default:
		args := r.URL.Query()
		months, err := resolvePeriod(queryString(args, "period"), queryString(args, "start"), queryString(args, "end"), s.now())
		if err != nil {
			failure(w, err, 400, "")
			return
		}
		switch path {
		case "transactions":
			result, err = ledgerTransactions(snapshot.rows, months, args)
			if err != nil {
				failure(w, err, 400, "")
				return
			}
			result["meta"] = snapshot.meta()
		case "summary":
			result["summary"] = ledgerBudget(snapshot.rows, months)
		case "cashflow":
			by := "month"
			if args.Has("by") {
				by = args.Get("by")
			}
			if !slices.Contains([]string{"month", "category", "breakdown"}, by) {
				failure(w, fail(400, "by must be 'month', 'category' or 'breakdown'"), 400, "")
				return
			}
			result["period"], result["cashflow"] = months.public(), ledgerCashflow(snapshot.rows, months, by)
		case "categories":
			result[path] = ledgerAggregate(snapshot.rows, months, "category")
		case "merchants":
			result[path] = ledgerAggregate(snapshot.rows, months, "merchant")
		case "trends":
			result[path] = ledgerCashflow(snapshot.rows, months, path)
		}
	}
	success(w, 200, result)
}
