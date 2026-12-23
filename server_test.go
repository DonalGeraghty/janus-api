package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"golang.org/x/oauth2"
)

const migrationTestSecret = "synthetic-migration-test-secret"

func testServer(db *database) *server {
	return &server{db: db, secret: []byte(migrationTestSecret),
		now: func() time.Time { return time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC) }, http: http.DefaultClient}
}

func fixture(t *testing.T, name string) object {
	t.Helper()
	raw, err := os.ReadFile("tests/fixtures/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var result object
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func request(t *testing.T, router http.Handler, method, path, token string, body object, status int) *httptest.ResponseRecorder {
	t.Helper()
	var content io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		content = bytes.NewReader(data)
	}
	r := httptest.NewRequest(method, path, content)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if status != 0 && w.Code != status {
		t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	return w
}

func responseJSON(t *testing.T, w *httptest.ResponseRecorder) object {
	t.Helper()
	var result object
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("%v in %s", err, w.Body)
	}
	return result
}

func compareJSON(t *testing.T, got, want any) {
	t.Helper()
	normalize := func(value any) any {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var result any
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if !reflect.DeepEqual(normalize(got), normalize(want)) {
		got, _ := json.Marshal(got)
		want, _ := json.Marshal(want)
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestAPIContract(t *testing.T) {
	contract := fixture(t, "api_contract")
	router := testServer(&database{}).routes()
	for _, row := range objects(contract["routes"]) {
		path := strings.NewReplacer("<path:filename>", "missing.txt", "<kind>", "categories",
			"<provider>", "openai", "<version>", "1", "<workspace>", "habits", "<habit_id>", "one",
			"<item_id>", "one", "<entry_id>", "one", "<rule_id>", "one", "<day>", "2026-11-24").Replace(str(row["path"]))
		for _, raw := range array(row["methods"]) {
			method := str(raw)
			t.Run(method+" "+path, func(t *testing.T) {
				response := request(t, router, method, path, "", nil, 0)
				if strings.HasPrefix(path, "/static/") {
					if response.Code != 404 {
						t.Fatalf("missing Flask static asset got HTTP %d", response.Code)
					}
				} else if response.Code == 404 || response.Code == 405 || response.Code >= 500 && path != "/api/internal/push/reminders" {
					t.Fatalf("route returned %d: %s", response.Code, response.Body)
				}
			})
		}
	}
	compareJSON(t, responseJSON(t, request(t, router, "GET", "/", "", nil, 200)), contract["index"])
	preflight := httptest.NewRequest("OPTIONS", "/api/finance/connection", nil)
	preflight.Header.Set("Origin", "http://localhost:5173")
	preflight.Header.Set("Access-Control-Request-Method", "PUT")
	preflight.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, preflight)
	if response.Code != 200 || response.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" ||
		!strings.Contains(response.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatalf("preflight returned %d %v", response.Code, response.Header())
	}
	request(t, router, "PATCH", "/api/auth/me", "", nil, 405)
	request(t, router, "GET", "/missing", "", nil, 404)
}

func TestPythonPasswordAndJWTCompatibility(t *testing.T) {
	account := obj(fixture(t, "migration_parity")["ported_account"])
	s := testServer(&database{})
	router := s.routes()
	for _, raw := range array(account["hashes"]) {
		hash := str(raw)
		if !verifyPassword(str(account["password"]), hash) || verifyPassword("wrong-password", hash) {
			t.Fatal("Werkzeug password compatibility failed")
		}
		err := s.db.run(t.Context(), func(tx *transaction) error {
			tx.set("users/legacy@example.test", object{"password_hash": hash, "account_id": "legacy-generation"})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		user := obj(responseJSON(t, request(t, router, "GET", "/api/auth/me", str(account["token"]), nil, 200))["user"])
		compareJSON(t, user["workspace_preferences"], object{"nutrition": true, "finance": true, "habits": true})
		request(t, router, "POST", "/api/auth/login", "", object{"email": " LEGACY@example.test ", "password": account["password"]}, 200)
	}
}

func registerTestUser(t *testing.T, router http.Handler, email string) (string, string) {
	t.Helper()
	body := responseJSON(t, request(t, router, "POST", "/api/auth/register", "", object{"email": email, "password": "test-password"}, 201))
	return str(body["token"]), str(obj(body["user"])["account_id"])
}

func sampleMeal() object {
	return object{"items": []object{{"food": "Lentils", "portion": "100 g", "calories": 116, "protein_g": 9.02}},
		"eaten_at": "2026-11-24T11:30:00+00:00", "source_message": "test food note",
		"client_request_id": "b9de3442-94ce-4a2d-b6d8-cab417397ea0"}
}

func exerciseAccount(t *testing.T, s *server) {
	t.Helper()
	router := s.routes()
	email := newID() + "@example.test"
	token, generation := registerTestUser(t, router, email)
	t.Cleanup(func() {
		_ = s.deleteAccount(context.Background(), identity{email, generation}, str(loadTestUser(s, email)["password_hash"]))
	})
	request(t, router, "PUT", "/api/user/workspaces/habits", token, object{"enabled": true}, 200)
	request(t, router, "PUT", "/api/habits/settings", token, object{"timezone": "Europe/Dublin"}, 200)
	label := responseJSON(t, request(t, router, "POST", "/api/habit-categories", token, object{"name": " Activities "}, 201))
	labelID := str(obj(label["item"])["id"])
	request(t, router, "POST", "/api/habit-groups", token, object{"name": "Straße"}, 201)
	request(t, router, "POST", "/api/habit-groups", token, object{"name": "STRASSE"}, 409)
	habit := responseJSON(t, request(t, router, "POST", "/api/habits", token,
		object{"name": "Walk", "days": []int{1, 0}, "start_date": "2026-11-24", "category_id": labelID}, 201))
	habitID := str(obj(habit["habit"])["id"])
	request(t, router, "PUT", "/api/habits/"+habitID+"/checkins/2026-11-24", token, object{"completed": true, "note": "legacy"}, 200)
	request(t, router, "PUT", "/api/habits/"+habitID, token, object{"days": []int{2}, "archived": true}, 200)
	listed := responseJSON(t, request(t, router, "GET", "/api/habits", token, nil, 200))
	compareJSON(t, obj(listed["stats"])[habitID], object{"current": 1, "best": 1, "rate": 100})
	request(t, router, "DELETE", "/api/habit-categories/"+labelID, token, nil, 200)
	request(t, router, "GET", "/api/habit-checkins?start=2026-11-24&end=2026-11-24", token, nil, 200)
	first := responseJSON(t, request(t, router, "POST", "/api/nutrition/entries", token, sampleMeal(), 201))
	changed := sampleMeal()
	changed["source_message"] = "retry"
	retry := responseJSON(t, request(t, router, "POST", "/api/nutrition/entries", token, changed, 201))
	compareJSON(t, first, retry)
	result := responseJSON(t, request(t, router, "GET", "/api/nutrition/entries?start=2026-11-24T10:00:00Z&end=2026-11-24T12:00:00Z", token, nil, 200))
	if len(objects(result["entries"])) != 1 {
		t.Fatalf("range results: %v", result)
	}
	external := responseJSON(t, request(t, router, "POST", "/api/user/external-llm-nutrition-token", token, nil, 200))
	key := str(external["token"])
	request(t, router, "HEAD", "/api/user/external-llm-nutrition-token", token, nil, 200)
	day := request(t, router, "GET", "/api/v1/external-llm/nutrition/today", key, nil, 200)
	if day.Header().Get("Cache-Control") != "no-store" || strings.Contains(day.Body.String(), "test food note") {
		t.Fatalf("external response exposed private details: %s", day.Body)
	}
	request(t, router, "GET", "/api/auth/me", key, nil, 401)
	request(t, router, "GET", "/api/v1/external-llm/nutrition/today", token, nil, 401)
	request(t, router, "DELETE", "/api/user/external-llm-nutrition-token", token, nil, 200)
	request(t, router, "GET", "/api/v1/external-llm/nutrition/today", key, nil, 401)
	selection := object{"provider": "mistral", "model": "mistral-small-2603"}
	request(t, router, "PUT", "/api/user/ai-settings", token, selection, 200)
	export := request(t, router, "GET", "/api/auth/account/export", token, nil, 200)
	account := responseJSON(t, export)
	compareJSON(t, obj(account["account"])["ai_selection"], selection)
	if len(objects(account["nutrition_entries"])) != 1 || export.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("export did not include complete owned nutrition records: %v", account)
	}
	request(t, router, "DELETE", "/api/auth/account", token, object{"password": "test-password"}, 200)
	newToken, currentID := registerTestUser(t, router, email)
	if currentID == generation {
		t.Fatal("registration reused a deleted account's generation")
	}
	t.Cleanup(func() {
		_ = s.deleteAccount(context.Background(), identity{email, currentID}, str(loadTestUser(s, email)["password_hash"]))
	})
	request(t, router, "GET", "/api/auth/me", token, nil, 401)
	clean := responseJSON(t, request(t, router, "GET", "/api/nutrition/entries?all=true", newToken, nil, 200))
	compareJSON(t, clean["entries"], []object{})
}

func loadTestUser(s *server, email string) object {
	user, _ := s.loadUser(context.Background(), email, false)
	return user
}

func TestAccountLifecycle(t *testing.T) { exerciseAccount(t, testServer(&database{})) }

func TestFirestoreCompatibility(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("set FIRESTORE_EMULATOR_HOST to run against a local Firestore emulator")
	}
	client, err := firestore.NewClient(t.Context(), "demo-janus-migration")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	s := testServer(&database{firestore: client})
	t.Run("account lifecycle", func(t *testing.T) { exerciseAccount(t, s) })
	t.Run("existing finance documents", func(t *testing.T) {
		router := s.routes()
		email := newID() + "@example.test"
		token, generation := registerTestUser(t, router, email)
		id := identity{email, generation}
		t.Cleanup(func() {
			_ = s.deleteAccount(context.Background(), id, str(loadTestUser(s, email)["password_hash"]))
		})
		t.Setenv("FINANCE_SHEETS_SERVICE_ACCOUNT", "reader@synthetic-project.iam.gserviceaccount.com")
		workbook := "test-legacy-demo-1234"
		if _, err := client.Doc(id.path()+financeSettingsPath).Set(t.Context(), object{
			"finance_service_account_approval": object{"account_id": id.id, "workbook_id": workbook},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.saveFinanceConnection(t.Context(), id, "service_account", workbook, "", ""); err != nil {
			t.Fatal(err)
		}
		request(t, router, "GET", "/api/finance/summary", token, nil, 409)
		exerciseRules(t, router, token)
		settings, err := client.Doc(id.path() + financeSettingsPath).Get(t.Context())
		if err != nil || obj(settings.Data()[financeApproval])["workbook_id"] != workbook {
			t.Fatalf("approval changed during rules operations: %v %v", settings, err)
		}
	})
}

func exerciseRules(t *testing.T, router http.Handler, token string) {
	t.Helper()
	csv := strings.Join(ruleHeader, ",") + "\n" +
		"FOOD,janus,Preview food,categorisation,merchant,equals,Example Market,set_category,Food,20,active,,Synthetic\n"
	request(t, router, "POST", "/api/finance/rules/import", token, object{"csv": csv, "mode": "preview"}, 200)
	request(t, router, "POST", "/api/finance/rules/import", token, object{"csv": csv, "mode": "commit"}, 201)
	request(t, router, "POST", "/api/finance/rules/import", token, object{"csv": csv, "mode": "commit"}, 200)
	request(t, router, "PUT", "/api/finance/rules/FOOD", token, object{"revision": 1, "name": "Updated"}, 200)
	request(t, router, "PUT", "/api/finance/rules/FOOD", token, object{"revision": 1, "name": "Stale"}, 409)
	request(t, router, "POST", "/api/finance/rules/restore/1", token, nil, 200)
	history := responseJSON(t, request(t, router, "GET", "/api/finance/rules/history", token, nil, 200))
	compareJSON(t, history["rule_set_version"], 3)
	request(t, router, "DELETE", "/api/finance/rules?rule_set_version=2", token, nil, 409)
	request(t, router, "DELETE", "/api/finance/rules?rule_set_version=3", token, nil, 200)
	request(t, router, "GET", "/api/finance/rules/export?format=csv", token, nil, 200)
	request(t, router, "GET", "/api/finance/rules/export?format=json", token, nil, 200)
}

func TestFinanceReportsMatchPython(t *testing.T) {
	s := testServer(&database{})
	s.demo = true
	if err := s.seedDemo(t.Context()); err != nil {
		t.Fatal(err)
	}
	router := s.routes()
	login := responseJSON(t, request(t, router, "POST", "/api/auth/login", "",
		object{"email": demoEmail, "password": demoPassword}, 200))
	if !flag(obj(login["user"])["is_demo"]) {
		t.Fatal("demo login lacked is_demo")
	}
	token := str(login["token"])
	request(t, router, "POST", "/api/finance/sync", token, nil, 201)
	exerciseRules(t, router, token)
	for endpoint, expected := range obj(fixture(t, "migration_parity")["reports"]) {
		t.Run(endpoint, func(t *testing.T) {
			actual := responseJSON(t, request(t, router, "GET", "/api/finance/"+endpoint, token, nil, 200))
			meta := obj(actual["meta"])
			if meta["source"] != "local_demo" || amount(meta["rule_set_version"]) != 0 {
				t.Fatalf("unexpected report metadata %v", meta)
			}
			delete(actual, "meta")
			compareJSON(t, actual, expected)
		})
	}
	request(t, router, "POST", "/api/finance/chat", token, object{"message": "What did I spend?"}, 403)
	other, _ := registerTestUser(t, router, "other@example.test")
	request(t, router, "GET", "/api/finance/summary", other, nil, 403)
}

func TestRulePreviewMatchesPython(t *testing.T) {
	data := obj(fixture(t, "migration_parity")["rule_preview"])
	rules, rows := objects(data["rules"]), objects(data["rows"])
	compareJSON(t, previewRules(rules, rows), data["results"])
	compareJSON(t, ruleConflicts(rules), data["conflicts"])
}

func TestPushSettingsAndSchedulerAuthorization(t *testing.T) {
	s := testServer(&database{})
	router := s.routes()
	t.Setenv("VAPID_PUBLIC_KEY", "")
	t.Setenv("VAPID_PRIVATE_KEY", "")
	t.Setenv("VAPID_SUBJECT", "")
	t.Setenv("PUSH_CRON_SECRET", "synthetic-cron-secret")
	token, generation := registerTestUser(t, router, "push@example.test")
	disabled := responseJSON(t, request(t, router, "PUT", "/api/user/push-settings", token, object{"enabled": "false"}, 200))
	compareJSON(t, disabled["settings"], object{"enabled": false, "local_time": "20:00", "timezone": "UTC"})
	request(t, router, "PUT", "/api/user/push-settings", token, object{"enabled": " false "}, 400)
	request(t, router, "PUT", "/api/user/push-settings", token, object{"enabled": true}, 503)
	t.Setenv("VAPID_PUBLIC_KEY", "synthetic-public")
	t.Setenv("VAPID_PRIVATE_KEY", "synthetic-private")
	t.Setenv("VAPID_SUBJECT", "mailto:push@example.test")
	settings := object{"enabled": true, "local_time": "12:00", "timezone": "Europe/Dublin"}
	request(t, router, "PUT", "/api/user/push-settings", token, settings, 200)
	result := responseJSON(t, request(t, router, "GET", "/api/user/push-settings", token, nil, 200))
	compareJSON(t, result["settings"], settings)
	endpoint := "https://push.example.test/device"
	request(t, router, "POST", "/api/user/push-subscriptions", token, object{"endpoint": endpoint, "expirationTime": "12.0",
		"keys": object{"p256dh": "synthetic-public-subscription-key", "auth": "synthetic-auth"}}, 201)
	err := s.account(t.Context(), identity{"push@example.test", generation}, func(tx *transaction, user object) error {
		if pushDue(user, s.now()) != "2026-11-24" {
			t.Fatal("enabled reminder was not due in Europe/Dublin")
		}
		stored, err := tx.get("users/push@example.test/push_subscriptions/" + digest(endpoint))
		if err != nil {
			return err
		}
		if stored["account_id"] != generation {
			t.Fatal("subscription was not bound to the owning account generation")
		}
		if expiration, ok := integer(stored["expirationTime"]); !ok || expiration != 12 {
			t.Fatalf("unexpected subscription expiration: %v", stored["expirationTime"])
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request(t, router, "POST", "/api/internal/push/reminders", "", nil, 401)
	request(t, router, "DELETE", "/api/user/push-subscriptions", token, object{"endpoint": endpoint}, 200)
	scheduled := httptest.NewRequest(http.MethodPost, "/api/internal/push/reminders", nil)
	scheduled.Header.Set("X-Cron-Secret", "synthetic-cron-secret")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, scheduled)
	compareJSON(t, responseJSON(t, response), object{"status": "success", "users": 0, "sent": 0, "failed": 0})
}

func TestApprovedSheetsSyncRetainsLastGoodSnapshot(t *testing.T) {
	s := testServer(&database{})
	router := s.routes()
	t.Setenv("FINANCE_SHEETS_SERVICE_ACCOUNT", "reader@synthetic-project.iam.gserviceaccount.com")
	token, gen := registerTestUser(t, router, "finance@example.test")
	id := identity{"finance@example.test", gen}
	s.finance.reader = readerEmail()
	s.finance.token = &oauth2.Token{AccessToken: "synthetic-token", Expiry: time.Now().Add(time.Hour)}
	workbook := "test-legacy-demo-1234"
	body := object{"workbook_id": workbook, "mode": "service_account"}
	broken := false
	calls := 0
	s.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Fatalf("Sheets authorization or method mismatch: %v", req.Method)
		}
		ledger, worth := demoGrids(s.now())
		switch {
		case strings.HasSuffix(req.URL.Path, "/values/'combined data'!A1:Q1"):
			ledger = ledger[:1]
		case strings.HasSuffix(req.URL.Path, "/values/"+snapshotRange):
			ledger = worth
		case !strings.HasSuffix(req.URL.Path, "/values/"+ledgerRange):
			t.Fatalf("unexpected Sheets GET %s", req.URL.Path)
		}
		code := 200
		if broken {
			code = 403
		}
		data, err := json.Marshal(object{"values": ledger})
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, err
	})}
	request(t, router, "PUT", "/api/finance/connection", token, body, 403)
	if calls != 0 {
		t.Fatal("looked up an unapproved workbook")
	}
	if err := s.account(t.Context(), id, func(tx *transaction, _ object) error {
		tx.set(id.path()+financeSettingsPath, object{financeApproval: object{"account_id": id.id, "workbook_id": workbook}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	request(t, router, "PUT", "/api/finance/connection", token, body, 200)
	good := responseJSON(t, request(t, router, "POST", "/api/finance/sync", token, nil, 201))
	broken = true
	request(t, router, "POST", "/api/finance/sync", token, nil, 409)
	status := responseJSON(t, request(t, router, "GET", "/api/finance/sync/status", token, nil, 200))
	if data := obj(status["sync"]); !flag(data["stale"]) || data["snapshot_id"] != obj(good["sync"])["snapshot_id"] {
		t.Fatalf("failed sync did not preserve the last good snapshot: %v", data)
	}
	request(t, router, "GET", "/api/finance/summary?period=all", token, nil, 200)
	request(t, router, "DELETE", "/api/finance/connection", token, nil, 200)
	request(t, router, "GET", "/api/finance/summary?period=all", token, nil, 403)
}

type testTransport func(*http.Request) (*http.Response, error)

func (transport testTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return transport(r)
}

func TestProviderStructuredMeals(t *testing.T) {
	analysis := object{"items": sampleMeal()["items"], "total_calories": 2, "total_protein_g": 0, "confidence": "high",
		"assumptions": []string{}, "needs_clarification": false, "clarification_question": ""}
	data, _ := json.Marshal(analysis)
	for _, provider := range []string{"openai", "mistral", "anthropic"} {
		t.Run(provider, func(t *testing.T) {
			s := testServer(&database{})
			s.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
				var body object
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				content := string(data)
				var response object
				switch provider {
				case "openai":
					if body["store"] != false || body["safety_identifier"] == nil {
						t.Fatalf("OpenAI privacy settings missing: %v", body)
					}
					response = object{"output": []object{{"content": []object{{"type": "output_text", "text": content}}}}}
				case "mistral":
					response = object{"choices": []object{{"message": object{"content": content}}}}
				case "anthropic":
					if req.Header.Get("X-Api-Key") == "" || obj(body["output_config"])["format"] == nil {
						t.Fatal("Anthropic request omitted credential or schema")
					}
					response = object{"content": []object{{"type": "text", "text": content}}}
				}
				encoded, err := json.Marshal(response)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(encoded)), Header: make(http.Header)}, err
			})}
			result, err := s.requestMeal(t.Context(), "example@example.test", provider, providerDefault(provider), "test-provider-key", "local prompt", []object{})
			if err != nil || result["total_calories"] != 116 || result["total_protein_g"] != 9.0 {
				t.Fatalf("deterministic meal totals were not recomputed: %v %v", result, err)
			}
		})
	}
}

func TestFinanceAgentUsesOnlyPinnedReadQueries(t *testing.T) {
	s := testServer(&database{})
	s.demo = true
	if err := s.seedDemo(t.Context()); err != nil {
		t.Fatal(err)
	}
	row := loadTestUser(s, demoEmail)
	id := identity{demoEmail, str(row["account_id"])}
	state, err := s.currentLedger(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	s.http = &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		count++
		var body object
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		result := `{"output":[{"type":"function_call","call_id":"test-call","name":"get_financial_totals","arguments":"{\"period\":\"this_month\",\"category\":\"Groceries\"}"}]}`
		if count == 2 {
			input := objects(body["input"])
			output := input[len(input)-1]
			if output["type"] != "function_call_output" || !strings.Contains(str(output["output"]), `"gross_spending_eur":"476.45"`) {
				return nil, fmt.Errorf("incorrect tool output: %v", output)
			}
			result = `{"output":[{"type":"message","content":[{"type":"output_text","text":"Groceries cost €476.45 in November."}]}]}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(result))}, nil
	})}
	answer, err := s.runFinanceAgent(t.Context(), id, state, "openai", "gpt-5.6-sol", "test-provider-key", "Groceries this month?", nil)
	if err != nil || count != 2 || obj(answer["meta"])["query_count"] != 1 {
		t.Fatalf("finance tool query failed: %v %v", answer, err)
	}
}
