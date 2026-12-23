package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/scrypt"
)

var workspaces = []string{"nutrition", "finance", "habits"}

func preferences(row object) object {
	result := object{}
	saved := obj(row["workspace_preferences"])
	for _, name := range workspaces {
		result[name] = saved[name] != false
	}
	return result
}

func newID() string { return strings.ReplaceAll(uuid.NewString(), "-", "") }

func normalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

func validEmail(email string) bool {
	return strings.Contains(email, "@") && !strings.Contains(email, "/") && textBetween(email, 1, 320)
}

func passwordHash(password string) (string, error) {
	salt := newID()
	hash, err := scrypt.Key([]byte(password), []byte(salt), 32768, 8, 1, 64)
	if err != nil {
		return "", err
	}
	return "scrypt:32768:8:1$" + salt + "$" + hex.EncodeToString(hash), nil
}

func verifyPassword(password, hash string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 3 || len(parts[1]) > 128 {
		return false
	}
	expected, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	var actual []byte
	switch method := strings.Split(parts[0], ":"); method[0] {
	case "scrypt":
		if len(method) != 4 || len(expected) != 64 {
			return false
		}
		n, nErr := strconv.Atoi(method[1])
		r, rErr := strconv.Atoi(method[2])
		p, pErr := strconv.Atoi(method[3])
		if nErr != nil || rErr != nil || pErr != nil || n < 2 || n > 65536 || r < 1 || r > 8 || p < 1 || p > 2 {
			return false
		}
		actual, err = scrypt.Key([]byte(password), []byte(parts[1]), n, r, p, 64)
	case "pbkdf2":
		if len(method) != 3 || method[1] != "sha256" || len(expected) != 32 {
			return false
		}
		iterations, parseErr := strconv.Atoi(method[2])
		if parseErr != nil || iterations < 1 || iterations > 2000000 {
			return false
		}
		actual, err = pbkdf2.Key(sha256.New, password, []byte(parts[1]), iterations, 32)
	default:
		return false
	}
	return err == nil && subtle.ConstantTimeCompare(actual, expected) == 1
}

type claims struct {
	AccountID string `json:"account_id"`
	jwt.RegisteredClaims
}

func bearerToken(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (s *server) tokenIdentity(raw string) (identity, error) {
	var claim claims
	_, err := jwt.ParseWithClaims(raw, &claim, func(_ *jwt.Token) (any, error) { return s.secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuedAt(), jwt.WithTimeFunc(s.now))
	if err != nil || claim.AccountID == "" || !validEmail(claim.Subject) {
		return identity{}, fail(401, "Unauthorized")
	}
	return identity{normalizeEmail(claim.Subject), claim.AccountID}, nil
}

func (s *server) authenticate(r *http.Request) (identity, object, error) {
	id, err := s.tokenIdentity(bearerToken(r))
	if err != nil {
		return id, nil, err
	}
	row, err := s.loadUser(r.Context(), id.email, true)
	if err != nil || row == nil || str(row["account_id"]) != id.id {
		return id, nil, fail(401, "Unauthorized")
	}
	return id, row, nil
}

func (s *server) loadUser(ctx context.Context, email string, live bool) (object, error) {
	var row object
	err := s.db.run(ctx, func(tx *transaction) error {
		var err error
		row, err = tx.get("users/" + email)
		return err
	})
	if err != nil || !live || !flag(row["account_deletion_in_progress"]) {
		return row, err
	}
	start, _ := row["account_deletion_started_at"].(time.Time)
	if s.now().Sub(start) >= 10*time.Minute {
		_ = s.deleteAccount(ctx, identity{email, str(row["account_id"])}, str(row["password_hash"]))
	}
	return nil, nil
}

func (s *server) authRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/auth/register", s.register)
	mux.HandleFunc("POST /api/auth/login", s.login)
	mux.HandleFunc("GET /api/auth/me", s.me)
	mux.HandleFunc("GET /api/auth/account/export", s.accountExport)
	mux.HandleFunc("DELETE /api/auth/account", s.accountDelete)
	mux.HandleFunc("PUT /api/user/workspaces/{workspace}", s.protected(s.workspace))
}

func (s *server) publicUser(id identity, row object) object {
	result := object{"email": id.email, "account_id": id.id, "workspace_preferences": preferences(row)}
	if s.demo && id.email == demoEmail {
		result["is_demo"] = true
	}
	return result
}

func (s *server) session(w http.ResponseWriter, code int, id identity, row object) {
	now := s.now()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{id.id, jwt.RegisteredClaims{
		Subject: id.email, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(7 * 24 * time.Hour)),
	}}).SignedString(s.secret)
	if err != nil {
		failure(w, err, 500, "Could not create session")
		return
	}
	success(w, code, object{"token": token, "user": s.publicUser(id, row)})
}

func (s *server) register(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(r)
	email, password := normalizeEmail(str(body["email"])), str(body["password"])
	switch {
	case !ok:
		failure(w, fail(400, "Invalid request"), 400, "Invalid request")
		return
	case !validEmail(email):
		failure(w, fail(400, "Invalid email"), 400, "Invalid email")
		return
	case !textBetween(password, 8, 4<<20):
		failure(w, fail(400, "Password must be at least 8 characters"), 400, "")
		return
	}
	hash, err := passwordHash(password)
	if err != nil {
		failure(w, err, 500, "Registration failed")
		return
	}
	id := identity{email, newID()}
	row := object{
		"email": email, "password_hash": hash, "account_id": id.id,
		"ai_provider": "openai", "ai_model": providerDefault("openai"),
		"workspace_preferences": object{"nutrition": true, "finance": false, "habits": false},
	}
	if s.db.firestore != nil {
		row["created_at"] = s.now().UTC()
	}
	err = s.db.run(r.Context(), func(tx *transaction) error {
		existing, err := tx.get(id.path())
		if err != nil {
			return err
		}
		if existing != nil {
			return fail(409, "An account with this email already exists")
		}
		tx.set(id.path(), row)
		return nil
	})
	if err != nil {
		failure(w, err, 500, "Registration failed")
		return
	}
	s.session(w, 201, id, row)
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	body, _ := readBody(r)
	email, password := normalizeEmail(str(body["email"])), str(body["password"])
	rejected := fail(401, "Invalid email or password")
	if !validEmail(email) || password == "" {
		failure(w, rejected, 401, "")
		return
	}
	row, err := s.loadUser(r.Context(), email, true)
	hash := str(row["password_hash"])
	if err != nil || !verifyPassword(password, hash) {
		failure(w, rejected, 401, "")
		return
	}
	id := identity{email, str(row["account_id"])}
	err = s.db.run(r.Context(), func(tx *transaction) error {
		var err error
		row, err = tx.get(id.path())
		if err != nil || row == nil || row["password_hash"] != hash || flag(row["account_deletion_in_progress"]) {
			return rejected
		}
		id.id = str(row["account_id"])
		if id.id == "" {
			id.id = newID()
			row["account_id"] = id.id
			tx.set(id.path(), row)
		}
		return nil
	})
	if err != nil {
		failure(w, rejected, 401, "")
		return
	}
	s.session(w, 200, id, row)
}

func (s *server) me(w http.ResponseWriter, r *http.Request) {
	id, row, err := s.authenticate(r)
	if err != nil {
		failure(w, err, 401, "Unauthorized")
		return
	}
	success(w, 200, object{"user": s.publicUser(id, row)})
}

func (s *server) workspace(w http.ResponseWriter, r *http.Request, id identity) {
	name := r.PathValue("workspace")
	body, _ := readBody(r)
	enabled, ok := body["enabled"].(bool)
	if !slices.Contains(workspaces, name) || len(body) != 1 || !ok {
		failure(w, fail(400, "Invalid workspace preference"), 400, "")
		return
	}
	var result object
	err := s.account(r.Context(), id, func(tx *transaction, row object) error {
		result = preferences(row)
		stored := maps.Clone(obj(row["workspace_preferences"]))
		if stored == nil {
			stored = object{}
		}
		stored[name] = enabled
		result[name] = enabled
		row["workspace_preferences"] = stored
		tx.set(id.path(), row)
		return nil
	})
	if err != nil {
		failure(w, err, 503, "Could not save workspace preference")
		return
	}
	success(w, 200, object{"workspace_preferences": result})
}

func (s *server) accountDelete(w http.ResponseWriter, r *http.Request) {
	id, err := s.tokenIdentity(bearerToken(r))
	if err != nil {
		failure(w, err, 401, "Unauthorized")
		return
	}
	row, err := s.loadUser(r.Context(), id.email, false)
	if err != nil || row == nil || row["account_id"] != id.id {
		failure(w, fail(401, "Unauthorized"), 401, "")
		return
	}
	body, ok := readBody(r)
	password := str(body["password"])
	hash := str(row["password_hash"])
	switch {
	case !ok:
		failure(w, fail(400, "Invalid request"), 400, "")
	case password == "":
		failure(w, fail(400, "Password is required"), 400, "")
	case !verifyPassword(password, hash):
		failure(w, fail(401, "Invalid password"), 401, "")
	default:
		if err := s.deleteAccount(r.Context(), id, hash); err != nil {
			failure(w, err, 500, "Could not delete account")
			return
		}
		success(w, 200, nil)
	}
}

func (s *server) deleteAccount(ctx context.Context, id identity, hash string) error {
	token := newID()
	err := s.db.run(ctx, func(tx *transaction) error {
		row, err := tx.get(id.path())
		if err != nil {
			return err
		}
		if row == nil || str(row["account_id"]) != id.id || row["password_hash"] != hash {
			return errors.New("account changed")
		}
		if stored := str(row["account_deletion_token"]); stored != "" && flag(row["account_deletion_in_progress"]) {
			token = stored
			return nil
		}
		row["account_deletion_in_progress"] = true
		row["account_deletion_token"] = token
		row["account_deletion_started_at"] = s.now().UTC()
		tx.set(id.path(), row)
		return nil
	})
	if err != nil {
		return err
	}
	guard := func(tx *transaction) (bool, error) {
		row, err := tx.get(id.path())
		if err != nil || row == nil {
			return false, err
		}
		if str(row["account_id"]) != id.id || !flag(row["account_deletion_in_progress"]) || row["account_deletion_token"] != token {
			return false, errors.New("account deletion state changed")
		}
		return true, nil
	}
	for _, collection := range []string{
		"private", "push_subscriptions", "nutrition_entries", "workout_history", "habits", "habit_checkins",
		"finance_rules", "finance_rule_history", "finance_settings", "finance_snapshots", "finance_sync_status",
		"flashcards", "flashcard_reviews", "garmin_cache", "garmin_settings",
	} {
		path := id.path() + "/" + collection
		for {
			count := 0
			err := s.db.run(ctx, func(tx *transaction) error {
				active, err := guard(tx)
				if err != nil || !active {
					return err
				}
				docs, err := tx.list(path, 200)
				if err != nil {
					return err
				}
				count = len(docs)
				for _, item := range docs {
					tx.remove(path + "/" + item.id)
				}
				return nil
			})
			if err != nil {
				return err
			}
			if count < 200 {
				break
			}
		}
	}
	err = s.db.run(ctx, func(tx *transaction) error {
		if active, err := guard(tx); err != nil || !active {
			return err
		}
		tx.remove(id.path())
		return nil
	})
	if err == nil {
		s.finance.mu.Lock()
		if s.finance.accounts[id.email].binding.accountID == id.id {
			delete(s.finance.accounts, id.email)
		}
		s.finance.mu.Unlock()
	}
	return err
}
