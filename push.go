package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

const (
	pushEnabled = "push_reminder_enabled"
	pushTime    = "push_reminder_time"
	pushZone    = "push_reminder_timezone"
	pushSent    = "push_reminder_last_sent_date"
	pushClaim   = "push_reminder_claim_date"
	pushClaimAt = "push_reminder_claimed_at"
)

var pushLocalTime = regexp.MustCompile(`^(?:[01][0-9]|2[0-3]):[0-5][0-9]$`)
var pushKey = regexp.MustCompile(`^[A-Za-z0-9_-]+={0,2}$`)

func pushConfiguration() object {
	public := strings.TrimSpace(os.Getenv("VAPID_PUBLIC_KEY"))
	return object{"configured": public != "" && strings.TrimSpace(os.Getenv("VAPID_PRIVATE_KEY")) != "" &&
		strings.TrimSpace(os.Getenv("VAPID_SUBJECT")) != "", "vapid_public_key": public}
}

func reminders(row object) object {
	when, zone := str(row[pushTime]), str(row[pushZone])
	if when == "" {
		when = "20:00"
	}
	if zone == "" {
		zone = "UTC"
	}
	return object{"enabled": flag(row[pushEnabled]), "local_time": when, "timezone": zone}
}

func pushEnabledInput(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case string:
		switch strings.ToLower(typed) {
		case "1", "on", "t", "true", "y", "yes":
			return true, true
		case "0", "off", "f", "false", "n", "no":
			return false, true
		}
	default:
		numeric, ok := number(value)
		if ok && (numeric == 0 || numeric == 1) {
			return numeric == 1, true
		}
	}
	return false, false
}

func pushExpirationInput(value any) (int, bool) {
	switch typed := value.(type) {
	case bool:
		if typed {
			return 1, true
		}
		return 0, true
	case string:
		whole, fraction, hasFraction := strings.Cut(strings.TrimSpace(typed), ".")
		if hasFraction && (fraction == "" || strings.Trim(fraction, "0") != "") {
			return 0, false
		}
		expiration, err := strconv.Atoi(whole)
		return expiration, err == nil
	default:
		if expiration, ok := integer(value); ok {
			return expiration, true
		}
		numeric, ok := number(value)
		expiration := int(numeric)
		return expiration, ok && float64(expiration) == numeric
	}
}

func (s *server) pushRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/user/push-settings", s.protected(s.pushSettings))
	mux.HandleFunc("PUT /api/user/push-settings", s.protected(s.pushSettings))
	mux.HandleFunc("POST /api/user/push-subscriptions", s.protected(s.pushSubscription))
	mux.HandleFunc("DELETE /api/user/push-subscriptions", s.protected(s.pushSubscription))
	mux.HandleFunc("POST /api/internal/push/reminders", s.dispatchReminders)
}

func (s *server) pushSettings(w http.ResponseWriter, r *http.Request, id identity) {
	config := pushConfiguration()
	result := object{}
	message := "Could not load push settings"
	write := r.Method == http.MethodPut
	var settings object
	if write {
		message = "Could not save push settings"
		data, _ := readBody(r)
		enabled, ok := pushEnabledInput(data["enabled"])
		settings = reminders(nil)
		settings["enabled"] = enabled
		for _, key := range []string{"local_time", "timezone"} {
			if value, present := data[key]; present {
				settings[key] = strings.TrimSpace(str(value))
			}
		}
		zone := str(settings["timezone"])
		_, zoneErr := time.LoadLocation(zone)
		if !ok || !keysAllowed(data, "enabled", "timezone", "local_time") || zoneErr != nil ||
			!textBetween(zone, 1, 100) || zone == "Local" || !pushLocalTime.MatchString(str(settings["local_time"])) {
			failure(w, fail(400, "Invalid push settings"), 400, "")
			return
		}
		if enabled && !flag(config["configured"]) {
			aiFailure(w, "push_not_configured", "Push reminders are not configured on the server", 503)
			return
		}
	}
	err := s.account(r.Context(), id, func(tx *transaction, row object) error {
		if write {
			row[pushEnabled], row[pushTime], row[pushZone] = settings["enabled"], settings["local_time"], settings["timezone"]
			row["push_reminder_updated_at"] = s.now().UTC()
			tx.set(id.path(), row)
		}
		result["settings"] = reminders(row)
		return nil
	})
	if err != nil {
		failure(w, err, 500, message)
		return
	}
	if !write {
		result["push"] = config
	}
	success(w, 200, result)
}

func pushEndpoint(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.User == nil &&
		textBetween(raw, 8, 4096)
}

func (s *server) pushSubscription(w http.ResponseWriter, r *http.Request, id identity) {
	data, _ := readBody(r)
	endpoint := strings.TrimSpace(str(data["endpoint"]))
	invalid := fail(400, "Invalid push subscription")
	if !pushEndpoint(endpoint) {
		failure(w, invalid, 400, "")
		return
	}
	path := id.path() + "/push_subscriptions/" + digest(endpoint)
	if r.Method == http.MethodDelete {
		if !keysAllowed(data, "endpoint") {
			failure(w, invalid, 400, "")
			return
		}
		err := s.account(r.Context(), id, func(tx *transaction, _ object) error {
			tx.remove(path)
			return nil
		})
		if err != nil {
			failure(w, err, 500, "Could not delete push subscription")
			return
		}
		success(w, 200, nil)
		return
	}
	keys := obj(data["keys"])
	dh, auth := strings.TrimSpace(str(keys["p256dh"])), strings.TrimSpace(str(keys["auth"]))
	expiration, eventOK := pushExpirationInput(data["expirationTime"])
	if !keysAllowed(data, "endpoint", "keys", "expirationTime") || len(keys) != 2 ||
		!textBetween(dh, 20, 512) || !textBetween(auth, 8, 256) || !pushKey.MatchString(dh) || !pushKey.MatchString(auth) ||
		(data["expirationTime"] != nil && (!eventOK || expiration < 0)) {
		failure(w, invalid, 400, "")
		return
	}
	if !flag(pushConfiguration()["configured"]) {
		aiFailure(w, "push_not_configured", "Push reminders are not configured on the server", 503)
		return
	}
	var expiry any
	if data["expirationTime"] != nil {
		expiry = expiration
	}
	err := s.account(r.Context(), id, func(tx *transaction, _ object) error {
		tx.set(path, object{
			"endpoint": endpoint, "expirationTime": expiry, "keys": object{"p256dh": dh, "auth": auth},
			"account_id": id.id, "updated_at": s.now().UTC(),
		})
		return nil
	})
	if err != nil {
		failure(w, err, 500, "Could not save push subscription")
		return
	}
	success(w, 201, nil)
}

func pushDue(row object, now time.Time) string {
	if !flag(row[pushEnabled]) || flag(row["account_deletion_in_progress"]) || str(row["account_id"]) == "" {
		return ""
	}
	settings := reminders(row)
	zone, err := time.LoadLocation(str(settings["timezone"]))
	if err != nil {
		return ""
	}
	local := now.In(zone)
	date := local.Format(dateLayout)
	if row[pushSent] == date || local.Format("15:04") < str(settings["local_time"]) {
		return ""
	}
	claimedAt, _ := row[pushClaimAt].(time.Time)
	if row[pushClaim] == date && now.Sub(claimedAt) < 10*time.Minute {
		return ""
	}
	return date
}

// Subscription URLs come from clients. Resolve and dial only public addresses,
// and do not follow redirects to a different destination.
func pushHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		dialer := net.Dialer{Timeout: 5 * time.Second}
		for _, remote := range addresses {
			remote = remote.Unmap()
			if remote.IsGlobalUnicast() && !remote.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(remote) {
				if conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(remote.String(), port)); err == nil {
					return conn, nil
				}
			}
		}
		return nil, errors.New("push destination unavailable")
	}
	return &http.Client{Transport: transport, Timeout: 12 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *server) dispatchReminders(w http.ResponseWriter, r *http.Request) {
	expected := os.Getenv("PUSH_CRON_SECRET")
	if expected == "" {
		failure(w, fail(503, "Push scheduler is not configured"), 503, "")
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Cron-Secret")), []byte(expected)) != 1 {
		failure(w, fail(401, "Unauthorized"), 401, "")
		return
	}
	users, sent, failed := 0, 0, 0
	config := pushConfiguration()
	if !flag(config["configured"]) {
		writeJSON(w, 200, object{"status": "not_configured", "users": users, "sent": sent, "failed": failed})
		return
	}
	var candidates []document
	_ = s.db.run(r.Context(), func(tx *transaction) error {
		var err error
		candidates, err = tx.list("users", 0, filter{pushEnabled, "==", true})
		return err
	})
	client := pushHTTPClient()
	defer client.CloseIdleConnections()
	for _, row := range candidates {
		now := s.now().UTC().Truncate(time.Microsecond)
		date := pushDue(row.data, now)
		if date == "" {
			continue
		}
		id := identity{row.id, str(row.data["account_id"])}
		path := id.path() + "/push_subscriptions"
		var subscriptions []document
		err := s.account(r.Context(), id, func(tx *transaction, current object) error {
			subscriptions = nil
			if pushDue(current, now) != date {
				return nil
			}
			rows, err := tx.list(path, 0, filter{"account_id", "==", id.id})
			if err != nil || len(rows) == 0 {
				return err
			}
			subscriptions = rows
			current[pushClaim], current[pushClaimAt] = date, now
			tx.set(id.path(), current)
			return nil
		})
		if err != nil || len(subscriptions) == 0 {
			continue
		}
		users++
		delivered := false
		for _, subscription := range subscriptions {
			status := sendReminder(r.Context(), client, subscription.data, str(config["vapid_public_key"]))
			if status >= 200 && status < 300 {
				sent++
				delivered = true
				continue
			}
			failed++
			if status == 404 || status == 410 {
				_ = s.account(r.Context(), id, func(tx *transaction, _ object) error {
					ref := path + "/" + subscription.id
					current, err := tx.get(ref)
					if err == nil && current != nil && current["updated_at"] == subscription.data["updated_at"] {
						tx.remove(ref)
					}
					return err
				})
			}
		}
		_ = s.account(r.Context(), id, func(tx *transaction, current object) error {
			claimedAt, _ := current[pushClaimAt].(time.Time)
			if current[pushClaim] != date || !claimedAt.Equal(now) {
				return nil
			}
			delete(current, pushClaim)
			delete(current, pushClaimAt)
			if delivered {
				current[pushSent] = date
			}
			tx.set(id.path(), current)
			return nil
		})
	}
	writeJSON(w, 200, object{"status": "success", "users": users, "sent": sent, "failed": failed})
}

func sendReminder(ctx context.Context, client *http.Client, row object, publicKey string) int {
	endpoint := str(row["endpoint"])
	if !pushEndpoint(endpoint) {
		return 0
	}
	keys := obj(row["keys"])
	payload, _ := json.Marshal(object{
		"title": "Nyx reminder", "body": "Take a moment to update your nutrition log.", "tag": "nyx-daily-reminder", "url": "/",
	})
	response, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
		Endpoint: endpoint, Keys: webpush.Keys{P256dh: str(keys["p256dh"]), Auth: str(keys["auth"])},
	}, &webpush.Options{
		HTTPClient: client, TTL: 3600, Subscriber: strings.TrimPrefix(strings.TrimSpace(os.Getenv("VAPID_SUBJECT")), "mailto:"),
		VAPIDPublicKey: publicKey, VAPIDPrivateKey: strings.TrimSpace(os.Getenv("VAPID_PRIVATE_KEY")),
	})
	if err != nil {
		return 0
	}
	defer response.Body.Close()
	return response.StatusCode
}
