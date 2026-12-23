package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (s *server) nutritionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/nutrition/entries", s.protected(s.nutritionList))
	mux.HandleFunc("POST /api/nutrition/entries", s.protected(s.nutritionWrite))
	mux.HandleFunc("PUT /api/nutrition/entries/{entry_id}", s.protected(s.nutritionWrite))
	mux.HandleFunc("DELETE /api/nutrition/entries/{entry_id}", s.protected(s.nutritionDelete))
	mux.HandleFunc("POST /api/nutrition/analyze", s.protected(s.mealAnalysis))
	mux.HandleFunc("POST /api/nutrition/conversation", s.protected(s.mealAnalysis))
	for _, method := range []string{"GET", "POST", "DELETE"} {
		mux.HandleFunc(method+" /api/user/external-llm-nutrition-token", s.externalToken)
	}
	for _, endpoint := range []string{"daily", "today", "history"} {
		mux.HandleFunc("GET /api/v1/external-llm/nutrition/"+endpoint, s.externalNutrition)
	}
}

func commonNumber(value any) (float64, bool) {
	if text, ok := value.(string); ok {
		n, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return number(value)
}

func foodItems(value any, minimum int) ([]object, bool) {
	items := array(value)
	if items == nil || len(items) < minimum || len(items) > 30 {
		return nil, false
	}
	result := make([]object, 0, len(items))
	for _, value := range items {
		item := obj(value)
		food, portion := strings.TrimSpace(str(item["food"])), strings.TrimSpace(str(item["portion"]))
		calories, caloriesOK := commonNumber(item["calories"])
		protein, proteinOK := commonNumber(item["protein_g"])
		if len(item) != 4 || !textBetween(food, 1, 200) || !textBetween(portion, 1, 200) ||
			!caloriesOK || calories < 0 || calories > 20000 || calories != math.Trunc(calories) ||
			!proteinOK || protein < 0 || protein > 2000 {
			return nil, false
		}
		result = append(result, object{"food": food, "portion": portion, "calories": int(calories), "protein_g": protein})
	}
	return result, true
}

func totals(items []object, caloriesKey, proteinKey string) (int, float64) {
	calories, protein := 0, 0.0
	for _, item := range items {
		calories += int(amount(item[caloriesKey]))
		protein += amount(item[proteinKey])
	}
	rounded, _ := strconv.ParseFloat(strconv.FormatFloat(protein, 'f', 1, 64), 64)
	return calories, rounded
}

func parseTimestamp(value string, requireZone bool) (time.Time, error) {
	value = strings.Replace(value, " ", "T", 1)
	layouts := []string{time.RFC3339Nano, "2006-01-02T15:04-07:00", "2006-01-02T15:04:05-0700", "2006-01-02T15:04-0700"}
	if !requireZone {
		layouts = append(layouts, "2006-01-02T15:04:05", "2006-01-02T15:04", dateLayout)
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC().Truncate(time.Microsecond), nil
		}
	}
	return time.Time{}, errors.New("invalid timestamp")
}

func nutritionInput(body object, now time.Time) (object, bool) {
	items, ok := foodItems(body["items"], 1)
	if !ok || !keysAllowed(body, "items", "eaten_at", "source_message", "client_request_id") {
		return nil, false
	}
	eatenAt := now
	if raw, present := body["eaten_at"]; present {
		if seconds, ok := number(raw); ok && math.Abs(seconds) < 253402300800000 {
			if math.Abs(seconds) > 2e10 {
				seconds /= 1000
			}
			eatenAt = time.UnixMicro(int64(seconds * 1e6)).UTC()
		} else {
			var err error
			eatenAt, err = parseTimestamp(str(raw), false)
			if err != nil {
				return nil, false
			}
		}
	}
	if body["source_message"] != nil && !textBetween(body["source_message"], 0, 2000) {
		return nil, false
	}
	var requestID any
	if raw := body["client_request_id"]; raw != nil {
		parsed, err := uuid.Parse(str(raw))
		if err != nil {
			return nil, false
		}
		requestID = parsed.String()
	}
	calories, protein := totals(items, "calories", "protein_g")
	return object{
		"items": items, "total_calories": calories, "total_protein_g": protein, "eaten_at": eatenAt,
		"created_at": now, "source_message": body["source_message"], "client_request_id": requestID,
	}, true
}

func publicNutrition(row document) object {
	result := object{"id": row.id, "items": objects(row.data["items"]),
		"total_calories": amount(row.data["total_calories"]), "total_protein_g": amount(row.data["total_protein_g"])}
	for _, key := range []string{"eaten_at", "created_at", "updated_at", "source_message", "client_request_id"} {
		result[key] = timestamp(row.data[key])
	}
	return result
}

func (s *server) nutritionWrite(w http.ResponseWriter, r *http.Request, id identity) {
	body, _ := readBody(r)
	now := s.now().UTC().Truncate(time.Microsecond)
	data, ok := nutritionInput(body, now)
	if !ok {
		failure(w, fail(400, "Invalid nutrition entry"), 400, "")
		return
	}
	create := r.Method == http.MethodPost
	entryID, statusCode, message := r.PathValue("entry_id"), 200, "Could not update nutrition entry"
	if create {
		entryID, statusCode, message = newID(), 201, "Could not save nutrition entry"
		if key := str(data["client_request_id"]); key != "" {
			entryID = "request_" + strings.ReplaceAll(key, "-", "")
		}
	} else if !itemIDPattern.MatchString(entryID) {
		failure(w, fail(400, "Invalid nutrition entry ID"), 400, "")
		return
	}
	path := id.path() + "/nutrition_entries/" + entryID
	result := data
	err := s.account(r.Context(), id, func(tx *transaction, _ object) error {
		previous, err := tx.get(path)
		if err != nil {
			return err
		}
		result = clone(data)
		if create && previous != nil {
			result = previous
			return nil
		}
		if !create {
			if previous == nil {
				return fail(404, "Nutrition entry not found")
			}
			if created, ok := previous["created_at"]; ok {
				result["created_at"] = created
			}
			result["updated_at"] = now
			delete(result, "client_request_id")
		}
		tx.set(path, result)
		return nil
	})
	if err != nil {
		failure(w, err, 500, message)
		return
	}
	success(w, statusCode, object{"entry": publicNutrition(document{entryID, result})})
}

func (s *server) nutritionDelete(w http.ResponseWriter, r *http.Request, id identity) {
	entryID := r.PathValue("entry_id")
	if !itemIDPattern.MatchString(entryID) {
		failure(w, fail(400, "Invalid nutrition entry ID"), 400, "")
		return
	}
	path := id.path() + "/nutrition_entries/" + entryID
	err := s.account(r.Context(), id, func(tx *transaction, _ object) error {
		row, err := tx.get(path)
		if err != nil {
			return err
		}
		if row == nil {
			return fail(404, "Nutrition entry not found")
		}
		tx.remove(path)
		return nil
	})
	if err != nil {
		failure(w, err, 500, "Could not delete nutrition entry")
		return
	}
	success(w, 200, nil)
}

func nutritionRows(tx *transaction, id identity, start, end time.Time, limit int) ([]object, error) {
	var filters []filter
	if !start.IsZero() {
		filters = []filter{{"eaten_at", ">=", start}, {"eaten_at", "<", end}}
	}
	rows, err := tx.query(id.path()+"/nutrition_entries", limit, "eaten_at", filters...)
	if err != nil {
		return nil, err
	}
	result := make([]object, 0, len(rows))
	for _, row := range rows {
		result = append(result, publicNutrition(row))
	}
	return result, nil
}

func (s *server) nutritionList(w http.ResponseWriter, r *http.Request, id identity) {
	args := r.URL.Query()
	all, date, start, end := args.Get("all") == "true", args.Get("date"), args.Get("start"), args.Get("end")
	var from, until time.Time
	var err error
	var message string
	switch {
	case args.Has("all") && !all:
		message = "All must be true when supplied"
	case all && (date != "" || start != "" || end != "" || args.Has("limit")):
		message = "All cannot be combined with date, start/end, or limit"
	case (start == "") != (end == ""):
		message = "Start and end must be supplied together"
	case date != "" && start != "":
		message = "Use either date or start/end, not both"
	case date != "":
		from, err = parseDate(date)
		until = from.AddDate(0, 0, 1)
		if err != nil {
			message = "Date must use YYYY-MM-DD"
		}
	case start != "":
		var endErr error
		from, err = parseTimestamp(start, true)
		until, endErr = parseTimestamp(end, true)
		switch {
		case err != nil || endErr != nil:
			message = "Start and end must be timezone-aware ISO-8601 datetimes"
		case !until.After(from):
			message = "End must be later than start"
		case until.Sub(from) > 8*24*time.Hour:
			message = "Date range cannot exceed eight days"
		}
	}
	limit, maximum := 50, 100
	if start != "" {
		limit, maximum = 500, 500
	}
	if message == "" && args.Has("limit") {
		limit, err = strconv.Atoi(strings.TrimSpace(args.Get("limit")))
		if err != nil {
			message = "Limit must be a number"
		}
	}
	if message != "" {
		failure(w, fail(400, message), 400, "")
		return
	}
	limit = min(max(limit, 1), maximum)
	fetchLimit := limit + 1
	if all {
		fetchLimit = 0
	}
	var result []object
	err = s.account(r.Context(), id, func(tx *transaction, _ object) error {
		var err error
		result, err = nutritionRows(tx, id, from, until, fetchLimit)
		return err
	})
	if err != nil {
		failure(w, err, 500, "Could not load nutrition entries")
		return
	}
	page := object{"start": nil, "end": nil, "limit": nil, "truncated": false}
	if start != "" {
		page["start"], page["end"] = iso(from), iso(until)
	}
	if !all {
		page["limit"] = limit
		page["truncated"] = len(result) > limit
		result = result[:min(len(result), limit)]
	}
	success(w, 200, object{"entries": result, "pagination": page})
}

const externalTokenField = "external_llm_nutrition_token_hash"

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func (s *server) externalToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, _, err := s.authenticate(r)
	if err != nil {
		failure(w, err, 401, "Unauthorized")
		return
	}
	result := object{"scope": "nutrition:read"}
	var hash any
	if r.Method == http.MethodPost {
		var entropy [32]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			failure(w, err, 503, "Token storage unavailable")
			return
		}
		token := "nyx_nut_" + base64.RawURLEncoding.EncodeToString(entropy[:])
		hash, result["token"] = digest(token), token
	}
	err = s.account(r.Context(), id, func(tx *transaction, row object) error {
		if r.Method != http.MethodGet {
			row[externalTokenField] = hash
			tx.set(id.path(), row)
		}
		result["active"] = str(row[externalTokenField]) != ""
		return nil
	})
	if err != nil {
		failure(w, err, 503, "Token storage unavailable")
		return
	}
	writeJSON(w, 200, result)
}

func (s *server) externalIdentity(ctx context.Context, token string) (identity, error) {
	var id identity
	if !strings.HasPrefix(token, "nyx_nut_") || len(token) != 51 {
		return id, fail(401, "Unauthorized")
	}
	err := s.db.run(ctx, func(tx *transaction) error {
		rows, err := tx.list("users", 2, filter{externalTokenField, "==", digest(token)})
		if err != nil {
			return err
		}
		if len(rows) != 1 || flag(rows[0].data["account_deletion_in_progress"]) || str(rows[0].data["account_id"]) == "" {
			return fail(401, "Unauthorized")
		}
		id = identity{rows[0].id, str(rows[0].data["account_id"])}
		return nil
	})
	return id, err
}

func (s *server) externalNutrition(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token := bearerToken(r)
	id, err := s.externalIdentity(r.Context(), token)
	if err != nil {
		failure(w, err, 503, "Nutrition unavailable")
		return
	}
	zone, _ := time.LoadLocation("Europe/Dublin")
	args := r.URL.Query()
	first, last := s.now().In(zone), time.Time{}
	history := strings.HasSuffix(r.URL.Path, "/history")
	if history {
		first, err = parseDate(args.Get("start"))
		if err == nil {
			last, err = parseDate(args.Get("end"))
		}
	} else if !strings.HasSuffix(r.URL.Path, "/today") {
		first, err = parseDate(args.Get("date"))
	}
	if err != nil {
		failure(w, fail(400, "Use YYYY-MM-DD dates"), 400, "")
		return
	}
	if history && (last.Before(first) || last.After(first.AddDate(0, 0, 30))) {
		failure(w, fail(400, "History requires 1–31 inclusive days"), 400, "")
		return
	}
	if !history {
		last = first
	}
	var result object
	err = s.account(r.Context(), id, func(tx *transaction, row object) error {
		if row[externalTokenField] != digest(token) {
			return fail(401, "Unauthorized")
		}
		days := []object{}
		for date := first; !date.After(last); date = date.AddDate(0, 0, 1) {
			year, month, day := date.Date()
			start := time.Date(year, month, day, 0, 0, 0, 0, zone)
			rows, err := nutritionRows(tx, id, start.UTC(), start.AddDate(0, 0, 1).UTC(), 501)
			if err != nil {
				return err
			}
			if len(rows) > 500 {
				return fail(422, "Daily entry limit exceeded")
			}
			calories, protein := totals(rows, "total_calories", "total_protein_g")
			dataStatus := "available"
			if len(rows) == 0 {
				dataStatus = "no_entries"
			}
			summary := object{
				"date": start.Format(dateLayout), "timezone": "Europe/Dublin", "entry_count": len(rows),
				"data_status": dataStatus, "totals": object{"calories": calories, "protein_g": protein},
			}
			if !history {
				for _, item := range rows {
					for _, private := range []string{"created_at", "updated_at", "source_message", "client_request_id"} {
						delete(item, private)
					}
				}
				summary["entries"] = rows
			}
			days = append(days, summary)
		}
		result = days[0]
		if history {
			result = object{"days": days}
		}
		return nil
	})
	if err != nil {
		failure(w, err, 503, "Nutrition unavailable")
		return
	}
	current, err := s.externalIdentity(r.Context(), token)
	if err != nil || current != id {
		if err == nil {
			err = fail(401, "Unauthorized")
		}
		failure(w, err, 503, "Nutrition unavailable")
		return
	}
	writeJSON(w, 200, result)
}
