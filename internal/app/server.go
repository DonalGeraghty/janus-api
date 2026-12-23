package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

type server struct {
	db      *database
	secret  []byte
	now     func() time.Time
	http    *http.Client
	cloud   *cloudServices
	finance financeState
	demo    bool
}

type apiError struct {
	code int
	body object
}

func (e *apiError) Error() string { return str(e.body["error"]) }

func fail(code int, message string) *apiError {
	return &apiError{code, object{"status": "error", "error": message}}
}

func failure(w http.ResponseWriter, err error, code int, message string) {
	var problem *apiError
	if !errors.As(err, &problem) {
		slog.Error("request failed", "error_type", fmt.Sprintf("%T", err))
		problem = fail(code, message)
	}
	writeJSON(w, problem.code, problem.body)
}

func writeJSON(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Error("could not encode response")
	}
}

func success(w http.ResponseWriter, code int, body object) {
	if body == nil {
		body = object{}
	}
	body["status"] = "success"
	writeJSON(w, code, body)
}

func readBody(r *http.Request) (object, bool) {
	if kind := strings.Split(r.Header.Get("Content-Type"), ";")[0]; kind != "application/json" && !strings.HasSuffix(kind, "+json") {
		return object{}, true
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	decoder.UseNumber()
	var body any
	if err := decoder.Decode(&body); err != nil {
		return object{}, true
	}
	if decoder.Decode(new(any)) != io.EOF {
		return object{}, true
	}
	if body == nil {
		return object{}, true
	}
	data, ok := body.(object)
	return data, ok
}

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

func array(value any) []any {
	switch typed := value.(type) {
	case []any:
		return typed
	case []object:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = item
		}
		return result
	}
	return nil
}

func objects(value any) []object {
	result := []object{}
	for _, item := range array(value) {
		if data := obj(item); data != nil {
			result = append(result, data)
		}
	}
	return result
}

func number(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case float64:
		return typed, !math.IsNaN(typed) && !math.IsInf(typed, 0)
	case json.Number:
		result, err := typed.Float64()
		return result, err == nil && !math.IsNaN(result) && !math.IsInf(result, 0)
	}
	return 0, false
}

func amount(value any) float64 {
	result, _ := number(value)
	return result
}

func integer(value any) (int, bool) {
	if raw, ok := value.(json.Number); ok {
		result, err := strconv.Atoi(string(raw))
		return result, err == nil
	}
	result, ok := number(value)
	return int(result), ok && result == float64(int(result))
}

func textBetween(value any, low, high int) bool {
	text, ok := value.(string)
	size := utf8.RuneCountInString(text)
	return ok && size >= low && size <= high
}

func keysAllowed(data object, allowed ...string) bool {
	for key := range data {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func iso(t time.Time) string {
	layout := "2006-01-02T15:04:05-07:00"
	if t.Nanosecond() != 0 {
		layout = "2006-01-02T15:04:05.000000-07:00"
	}
	return t.Format(layout)
}

func timestamp(value any) any {
	if date, ok := value.(time.Time); ok {
		return iso(date)
	}
	return value
}

const dateLayout = "2006-01-02"

func parseDate(value string) (time.Time, error) {
	result, err := time.Parse(dateLayout, value)
	if err != nil || result.Year() < 1 || result.Format(dateLayout) != value {
		return time.Time{}, errors.New("invalid calendar date")
	}
	return result, nil
}

var itemIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var caseFold = cases.Fold()

type identity struct {
	email string
	id    string
}

func (id identity) path() string { return "users/" + id.email }

type authenticatedHandler func(http.ResponseWriter, *http.Request, identity)

func (s *server) protected(endpoint authenticatedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, _, err := s.authenticate(r)
		if err != nil {
			failure(w, err, 401, "Unauthorized")
			return
		}
		endpoint(w, r, id)
	}
}

func (s *server) account(ctx context.Context, id identity, action func(*transaction, object) error) error {
	return s.db.run(ctx, func(tx *transaction) error {
		row, err := tx.get(id.path())
		if err != nil {
			return err
		}
		if row == nil || str(row["account_id"]) != id.id || flag(row["account_deletion_in_progress"]) {
			return fail(401, "Unauthorized")
		}
		return action(tx, row)
	})
}

//go:embed assets/index.json
var indexBody []byte

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(indexBody)
	})
	mux.HandleFunc("GET /health", s.health)
	s.authRoutes(mux)
	s.habitRoutes(mux)
	s.nutritionRoutes(mux)
	s.aiRoutes(mux)
	s.pushRoutes(mux)
	s.financeRoutes(mux)
	s.ruleRoutes(mux)
	mux.HandleFunc("GET /static/{filename...}", func(w http.ResponseWriter, _ *http.Request) {
		failure(w, fail(404, "Not found"), 404, "")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.unmatchedRoute(mux, w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if origin := r.Header.Get("Origin"); origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				w.Header().Set("Access-Control-Allow-Methods", "DELETE, GET, OPTIONS, POST, PUT")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			}
		}
		start := time.Now()
		recorder := &statusWriter{ResponseWriter: w, status: 200}
		defer func() {
			if recover() != nil && !recorder.written {
				slog.Error("request panicked", "method", r.Method, "path", r.URL.Path)
				failure(recorder, fail(500, "Internal server error"), 500, "Internal server error")
			}
			slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", recorder.status, "duration", time.Since(start))
		}()
		if s.demo && demoBlocks(r) {
			aiFailure(recorder, "local_demo_only", "Local demo uses synthetic data. AI calls and external connections are disabled.", 403)
			return
		}
		if r.Method == http.MethodHead {
			head := *r
			head.Method = http.MethodGet
			mux.ServeHTTP(recorder, &head)
			return
		}
		mux.ServeHTTP(recorder, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status  int
	written bool
}

func (w *statusWriter) WriteHeader(status int) {
	if w.written {
		return
	}
	w.written = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if !w.written {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(data)
}

func (s *server) unmatchedRoute(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) {
	path, label := strings.CutPrefix(r.URL.Path, "/api/habit-")
	if label {
		parts := strings.Split(path, "/")
		if parts[0] != "" && ((len(parts) == 1 && r.Method == "POST") ||
			(len(parts) == 2 && parts[1] != "" && (r.Method == "PUT" || r.Method == "DELETE"))) {
			if _, _, err := s.authenticate(r); err != nil {
				failure(w, err, 401, "Unauthorized")
				return
			}
		}
	}
	var allowed []string
	for _, method := range []string{"DELETE", "GET", "HEAD", "POST", "PUT"} {
		probe := *r
		probe.Method = method
		if _, pattern := mux.Handler(&probe); pattern != "" && pattern != "/" {
			allowed = append(allowed, method)
		}
	}
	if len(allowed) != 0 {
		allowed = append(allowed, "OPTIONS")
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		if r.Method == http.MethodOptions {
			w.WriteHeader(200)
		} else {
			failure(w, fail(405, "Method Not Allowed"), 405, "")
		}
		return
	}
	failure(w, fail(404, "Not found"), 404, "")
}
func (s *server) health(w http.ResponseWriter, r *http.Request) {
	count := 0
	available := s.db.firestore != nil
	if !available {
		_ = s.db.run(r.Context(), func(tx *transaction) error {
			users, err := tx.list("users", 0)
			count = len(users)
			return err
		})
	}
	writeJSON(w, 200, object{"status": "healthy", "database": object{
		"firestore_available": available, "users_firestore": available, "users_in_memory_count": count,
	}})
}
