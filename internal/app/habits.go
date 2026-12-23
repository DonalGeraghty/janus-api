package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed assets/habit_icons.json
var habitIconJSON []byte

var habitIcons = func() []string {
	var records []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(habitIconJSON, &records); err != nil {
		panic(err)
	}
	icons := make([]string, len(records))
	for i, record := range records {
		icons[i] = record.ID
	}
	return icons
}()

var habitColour = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
var invalidHabit = &apiError{400, object{
	"status": "error", "error": "Invalid habit data", "message": "Check the name, schedule, colour, and other fields.",
}}

func (s *server) habitRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/habits", s.protected(s.habitsList))
	mux.HandleFunc("POST /api/habits", s.protected(s.habitWrite))
	mux.HandleFunc("PUT /api/habits/{habit_id}", s.protected(s.habitWrite))
	mux.HandleFunc("DELETE /api/habits/{habit_id}", s.protected(s.habitDelete))
	mux.HandleFunc("PUT /api/habits/settings", s.protected(s.habitSettings))
	mux.HandleFunc("GET /api/habit-checkins", s.protected(s.checkinsList))
	mux.HandleFunc("PUT /api/habits/{habit_id}/checkins/{day}", s.protected(s.checkinSave))
	for _, kind := range []string{"categories", "groups"} {
		endpoint := s.protected(func(w http.ResponseWriter, r *http.Request, id identity) {
			s.habitLabel(w, r, id, kind)
		})
		mux.HandleFunc("POST /api/habit-"+kind, endpoint)
		mux.HandleFunc("PUT /api/habit-"+kind+"/{item_id}", endpoint)
		mux.HandleFunc("DELETE /api/habit-"+kind+"/{item_id}", endpoint)
	}
}

func (s *server) habitState(ctx context.Context, id identity, action func(*transaction, object) error) error {
	return s.account(ctx, id, func(tx *transaction, _ object) error {
		path := id.path() + "/habits/state"
		state, err := tx.get(path)
		if err != nil {
			return err
		}
		if state == nil {
			state = object{"account_id": id.id, "habits": []object{}, "categories": []object{}, "groups": []object{}, "timezone": nil}
		}
		if state["account_id"] != id.id {
			return fail(409, "Account generation does not match habit data")
		}
		before, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := action(tx, state); err != nil {
			return err
		}
		after, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if len(after) > 850000 {
			return fail(409, "Habit storage limit reached. Archive or remove unused habits.")
		}
		if string(before) != string(after) {
			tx.set(path, state)
		}
		return nil
	})
}

func habitDay(now time.Time, zone string) time.Time {
	local := time.UTC
	if zone != "" {
		if parsed, err := time.LoadLocation(zone); err == nil {
			local = parsed
		}
	}
	year, month, day := now.In(local).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func habitDue(habit object, day time.Time) bool {
	date := day.Format(dateLayout)
	if date < str(habit["start_date"]) {
		return false
	}
	revisions := objects(habit["schedule_history"])
	for i := len(revisions) - 1; i >= 0; i-- {
		revision := revisions[i]
		if str(revision["effective_from"]) > date {
			continue
		}
		if flag(revision["archived"]) {
			return false
		}
		for _, value := range array(revision["days"]) {
			if int(amount(value)) == (int(day.Weekday())+6)%7 {
				return true
			}
		}
		return false
	}
	return false
}

func habitStats(habit object, checked map[string]bool, today time.Time) object {
	start, err := parseDate(str(habit["start_date"]))
	current, best, recent, doneRecent := 0, 0, 0, 0
	for day := start; err == nil && !day.After(today); day = day.AddDate(0, 0, 1) {
		if !habitDue(habit, day) {
			continue
		}
		done := checked[day.Format(dateLayout)]
		if done {
			current++
			best = max(best, current)
		} else if day.Before(today) {
			current = 0
		}
		if !day.Before(today.AddDate(0, 0, -29)) && (done || day.Before(today)) {
			recent++
			if done {
				doneRecent++
			}
		}
	}
	rate := 0
	if recent > 0 {
		rate = int(math.RoundToEven(100 * float64(doneRecent) / float64(recent)))
	}
	return object{"current": current, "best": best, "rate": rate}
}

func publicCheckin(row document) object {
	result := object{"id": row.id}
	for _, key := range []string{"habit_id", "date", "completed"} {
		if value, ok := row.data[key]; ok {
			result[key] = value
		}
	}
	return result
}

func (s *server) habitsList(w http.ResponseWriter, r *http.Request, id identity) {
	var result object
	err := s.habitState(r.Context(), id, func(tx *transaction, state object) error {
		entries, err := tx.list(id.path()+"/habit_checkins", 0)
		if err != nil {
			return err
		}
		today := habitDay(s.now(), str(state["timezone"]))
		habits := objects(state["habits"])
		visible := make(map[string]bool)
		for _, habit := range habits {
			visible[str(habit["id"])] = true
		}
		todayEntries := []object{}
		checked := make(map[string]map[string]bool)
		for _, entry := range entries {
			habitID, day := str(entry.data["habit_id"]), str(entry.data["date"])
			if !visible[habitID] {
				continue
			}
			if day == today.Format(dateLayout) {
				todayEntries = append(todayEntries, publicCheckin(entry))
			}
			if flag(entry.data["completed"]) {
				if checked[habitID] == nil {
					checked[habitID] = make(map[string]bool)
				}
				checked[habitID][day] = true
			}
		}
		stats := object{}
		for _, habit := range habits {
			habitID := str(habit["id"])
			stats[habitID] = habitStats(habit, checked[habitID], today)
		}
		result = object{
			"habits": habits, "categories": objects(state["categories"]), "groups": objects(state["groups"]),
			"timezone": state["timezone"], "stats": stats, "today_checkins": todayEntries,
		}
		return nil
	})
	finishHabit(w, 200, result, err)
}

func finishHabit(w http.ResponseWriter, code int, result object, err error) {
	if err != nil {
		failure(w, err, 503, "Habit storage is unavailable")
		return
	}
	success(w, code, result)
}

func validateHabit(body object, create bool) bool {
	if len(body) == 0 {
		return false
	}
	if create {
		if body["name"] == nil || body["days"] == nil || body["start_date"] == nil {
			return false
		}
		defaults := object{"description": "", "icon": "check", "colour": "#d9c5a3", "category_id": nil, "group_id": nil}
		for key, value := range defaults {
			if _, ok := body[key]; !ok {
				body[key] = value
			}
		}
	}
	for key, value := range body {
		if text, ok := value.(string); ok {
			value = strings.TrimSpace(text)
			body[key] = value
		}
		switch key {
		case "name":
			if !textBetween(value, 1, 120) {
				return false
			}
		case "description":
			if !textBetween(value, 0, 1000) {
				return false
			}
		case "icon":
			if !slices.Contains(habitIcons, str(value)) {
				return false
			}
		case "colour":
			if !habitColour.MatchString(str(value)) {
				return false
			}
		case "category_id", "group_id":
			if value != nil && !itemIDPattern.MatchString(str(value)) {
				return false
			}
		case "start_date":
			if _, err := parseDate(str(value)); !create || err != nil {
				return false
			}
		case "order":
			if order, ok := integer(value); create || !ok || order < 0 || order > 100 {
				return false
			} else {
				body[key] = order
			}
		case "archived":
			if _, ok := value.(bool); create || !ok {
				return false
			}
		case "days":
			days := array(value)
			if len(days) < 1 || len(days) > 7 {
				return false
			}
			sorted := []int{}
			for _, raw := range days {
				day, ok := integer(raw)
				if !ok || day < 0 || day > 6 || slices.Contains(sorted, day) {
					return false
				}
				sorted = append(sorted, day)
			}
			slices.Sort(sorted)
			for i, day := range sorted {
				days[i] = day
			}
		default:
			return false
		}
	}
	return true
}

func indexOf(rows []object, id string) int {
	return slices.IndexFunc(rows, func(row object) bool { return row["id"] == id })
}

func resetOrder(rows []object) {
	for i, item := range rows {
		item["order"] = i
	}
}

func reorder(rows []object, index, order int) []object {
	item := rows[index]
	rows = slices.Delete(rows, index, index+1)
	rows = slices.Insert(rows, min(order, len(rows)), item)
	resetOrder(rows)
	return rows
}

func (s *server) habitWrite(w http.ResponseWriter, r *http.Request, id identity) {
	body, _ := readBody(r)
	create := r.Method == http.MethodPost
	if !validateHabit(body, create) {
		finishHabit(w, 400, nil, invalidHabit)
		return
	}
	itemID, code := r.PathValue("habit_id"), 200
	if create {
		itemID, code = newID(), 201
	}
	if !itemIDPattern.MatchString(itemID) {
		finishHabit(w, 400, nil, fail(400, "Invalid habit or label ID"))
		return
	}
	var result object
	err := s.habitState(r.Context(), id, func(_ *transaction, state object) error {
		habits := objects(state["habits"])
		for key, group := range map[string]string{"category_id": "categories", "group_id": "groups"} {
			if choice := str(body[key]); choice != "" && indexOf(objects(state[group]), choice) < 0 {
				return fail(400, "Choose an existing category and group")
			}
		}
		today := habitDay(s.now(), str(state["timezone"]))
		var habit object
		if create {
			if len(habits) >= 100 {
				return fail(409, "You can have up to 100 habits")
			}
			start, _ := parseDate(str(body["start_date"]))
			if start.Before(today) || start.After(today.AddDate(0, 0, 3650)) {
				return fail(400, "Start date must be today or within the next ten years")
			}
			habit = clone(body)
			habit["id"], habit["archived"], habit["order"] = itemID, false, len(habits)
			habit["schedule_history"] = []object{{"effective_from": body["start_date"], "days": body["days"], "archived": false}}
			habits = append(habits, habit)
		} else {
			index := indexOf(habits, itemID)
			if index < 0 {
				return fail(404, "Habit not found")
			}
			habit = habits[index]
			maps.Copy(habit, body)
			if _, archived := body["archived"]; archived || body["days"] != nil {
				effective := max(today.AddDate(0, 0, 1).Format(dateLayout), str(habit["start_date"]))
				revisions := slices.DeleteFunc(objects(habit["schedule_history"]), func(item object) bool {
					return str(item["effective_from"]) >= effective
				})
				habit["schedule_history"] = append(revisions, object{
					"effective_from": effective, "days": habit["days"], "archived": habit["archived"],
				})
			}
			if order, ok := integer(body["order"]); ok {
				habits = reorder(habits, index, order)
			}
		}
		state["habits"] = habits
		result = object{"habit": habit}
		return nil
	})
	finishHabit(w, code, result, err)
}

func (s *server) habitDelete(w http.ResponseWriter, r *http.Request, id identity) {
	itemID := r.PathValue("habit_id")
	if !itemIDPattern.MatchString(itemID) {
		finishHabit(w, 400, nil, fail(400, "Invalid habit or label ID"))
		return
	}
	err := s.habitState(r.Context(), id, func(_ *transaction, state object) error {
		habits := slices.DeleteFunc(objects(state["habits"]), func(item object) bool { return item["id"] == itemID })
		resetOrder(habits)
		state["habits"] = habits
		return nil
	})
	for err == nil {
		count := 0
		err = s.account(r.Context(), id, func(tx *transaction, _ object) error {
			path := id.path() + "/habit_checkins"
			entries, err := tx.list(path, 400, filter{"habit_id", "==", itemID})
			if err != nil {
				return err
			}
			count = len(entries)
			for _, entry := range entries {
				tx.remove(path + "/" + entry.id)
			}
			return nil
		})
		if count < 400 {
			break
		}
	}
	finishHabit(w, 200, nil, err)
}

func (s *server) habitSettings(w http.ResponseWriter, r *http.Request, id identity) {
	body, _ := readBody(r)
	zone := strings.TrimSpace(str(body["timezone"]))
	if _, err := time.LoadLocation(zone); len(body) != 1 || !textBetween(zone, 1, 100) || zone == "Local" || err != nil {
		finishHabit(w, 400, nil, invalidHabit)
		return
	}
	err := s.habitState(r.Context(), id, func(_ *transaction, state object) error {
		state["timezone"] = zone
		return nil
	})
	finishHabit(w, 200, object{"timezone": zone}, err)
}

func (s *server) checkinsList(w http.ResponseWriter, r *http.Request, id identity) {
	today := habitDay(s.now(), "UTC")
	args := r.URL.Query()
	start, end := today.AddDate(0, 0, -31).Format(dateLayout), today.Format(dateLayout)
	if args.Has("start") {
		start = args.Get("start")
	}
	if args.Has("end") {
		end = args.Get("end")
	}
	first, firstErr := parseDate(start)
	last, lastErr := parseDate(end)
	if firstErr != nil || lastErr != nil {
		finishHabit(w, 400, nil, fail(400, "Use valid YYYY-MM-DD start and end dates"))
		return
	}
	if first.After(last) || last.After(first.AddDate(0, 0, 365)) {
		finishHabit(w, 400, nil, fail(400, "Choose a date range of at most 366 days"))
		return
	}
	result := []object{}
	err := s.habitState(r.Context(), id, func(tx *transaction, state object) error {
		rows, err := tx.list(id.path()+"/habit_checkins", 0, filter{"date", ">=", start}, filter{"date", "<=", end})
		if err != nil {
			return err
		}
		result = []object{}
		for _, row := range rows {
			if indexOf(objects(state["habits"]), str(row.data["habit_id"])) >= 0 {
				result = append(result, publicCheckin(row))
			}
		}
		return nil
	})
	finishHabit(w, 200, object{"checkins": result}, err)
}

func (s *server) checkinSave(w http.ResponseWriter, r *http.Request, id identity) {
	body, _ := readBody(r)
	delete(body, "note")
	completed, ok := body["completed"].(bool)
	if len(body) != 1 || !ok {
		finishHabit(w, 400, nil, invalidHabit)
		return
	}
	habitID, day := r.PathValue("habit_id"), r.PathValue("day")
	if !itemIDPattern.MatchString(habitID) {
		finishHabit(w, 400, nil, fail(400, "Invalid habit or label ID"))
		return
	}
	chosen, err := parseDate(day)
	if err != nil {
		finishHabit(w, 400, nil, fail(400, "Use a valid YYYY-MM-DD date"))
		return
	}
	entryID := habitID + "_" + day
	result := object{"habit_id": habitID, "date": day, "completed": completed}
	err = s.habitState(r.Context(), id, func(tx *transaction, state object) error {
		habits := objects(state["habits"])
		index := indexOf(habits, habitID)
		if index < 0 {
			return fail(404, "Habit not found")
		}
		habit := habits[index]
		if chosen.After(habitDay(s.now(), str(state["timezone"]))) || day < str(habit["start_date"]) {
			return fail(400, "Check-ins must be between the habit start date and today")
		}
		if completed && !habitDue(habit, chosen) {
			return fail(400, "This habit was not scheduled on that date")
		}
		path := id.path() + "/habit_checkins/" + entryID
		previous, err := tx.get(path)
		if err != nil {
			return err
		}
		if previous == nil {
			previous = object{}
		}
		maps.Copy(previous, result)
		tx.set(path, previous)
		return nil
	})
	finishHabit(w, 200, object{"checkin": publicCheckin(document{entryID, result})}, err)
}

func (s *server) habitLabel(w http.ResponseWriter, r *http.Request, id identity, kind string) {
	body, _ := readBody(r)
	name := strings.TrimSpace(str(body["name"]))
	create, remove := r.Method == "POST", r.Method == "DELETE"
	itemID, code := r.PathValue("item_id"), 200
	order, orderOK := integer(body["order"])
	_, hasName := body["name"]
	_, hasOrder := body["order"]
	if !remove && (len(body) == 0 || !keysAllowed(body, "name", "order") ||
		(create && (!hasName || hasOrder)) || (hasName && !textBetween(name, 1, 60)) ||
		(hasOrder && (!orderOK || order < 0 || order > 50))) {
		finishHabit(w, 400, nil, invalidHabit)
		return
	}
	if create {
		itemID, code = newID(), 201
	} else if !itemIDPattern.MatchString(itemID) {
		finishHabit(w, 400, nil, fail(400, "Invalid habit or label ID"))
		return
	}
	var result object
	err := s.habitState(r.Context(), id, func(_ *transaction, state object) error {
		items := objects(state[kind])
		index := indexOf(items, itemID)
		if !create && index < 0 {
			return fail(404, "Category or group not found")
		}
		if !remove && hasName {
			foldedName := caseFold.String(name)
			for _, item := range items {
				if item["id"] != itemID && caseFold.String(str(item["name"])) == foldedName {
					return fail(409, "That category or group already exists")
				}
			}
		}
		var item object
		switch {
		case remove:
			item = items[index]
			items = slices.Delete(items, index, index+1)
			field := "category_id"
			if kind == "groups" {
				field = "group_id"
			}
			for _, habit := range objects(state["habits"]) {
				if habit[field] == itemID {
					habit[field] = nil
				}
			}
		case create:
			if len(items) >= 50 {
				return fail(409, "You can have up to 50 categories or groups")
			}
			item = object{"name": name, "id": itemID, "order": len(items)}
			items = append(items, item)
		default:
			item = items[index]
			if hasName {
				item["name"] = name
			}
			if hasOrder {
				items = reorder(items, index, order)
			}
		}
		resetOrder(items)
		state[kind] = items
		result = object{"item": item}
		return nil
	})
	finishHabit(w, code, result, err)
}
