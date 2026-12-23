package main

import (
	"net/http"
	"slices"
	"strings"
	"time"
)

func (s *server) accountExport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, user, err := s.authenticate(r)
	if err != nil {
		failure(w, fail(401, "Sign in to download your data."), 401, "")
		return
	}
	var habits object
	var nutrition []object
	var reminderSettings object
	err = s.habitState(r.Context(), id, func(tx *transaction, state object) error {
		entries, err := tx.list(id.path()+"/habit_checkins", 0)
		if err != nil {
			return err
		}
		checkins := []object{}
		for _, entry := range entries {
			checkins = append(checkins, publicCheckin(entry))
		}
		slices.SortFunc(checkins, func(a, b object) int {
			if order := strings.Compare(str(a["date"]), str(b["date"])); order != 0 {
				return order
			}
			return strings.Compare(str(a["id"]), str(b["id"]))
		})
		habits = object{"habits": state["habits"], "categories": state["categories"], "groups": state["groups"],
			"timezone": state["timezone"], "checkins": checkins}
		return nil
	})
	if err != nil {
		failure(w, err, 503, "Habit storage is unavailable")
		return
	}
	err = s.account(r.Context(), id, func(tx *transaction, row object) error {
		reminderSettings = reminders(row)
		var err error
		nutrition, err = nutritionRows(tx, id, time.Time{}, time.Time{}, 0)
		return err
	})
	if err != nil {
		failure(w, err, 503, "Could not export your nutrition history. Try again.")
		return
	}
	var finance object
	err = s.withRules(r.Context(), id, func(set *ruleSet) error {
		history, err := set.history(true)
		finance = object{"rules": set.visible(true, "", "", true), "rule_history": history,
			"rule_set_version": set.version, "ledger_included": false}
		return err
	})
	if err != nil {
		failure(w, err, 503, "Finance storage is unavailable")
		return
	}
	current, err := s.currentLedger(r.Context(), id)
	if err == nil && current.snapshot != nil {
		snapshot := current.snapshot
		finance["ledger_included"] = true
		finance["ledger"] = object{"snapshot_id": snapshot.id, "workbook_id": current.binding.workbook,
			"imported_at": snapshot.fetchedAt, "coverage": snapshot.coverage, "warnings": snapshot.warnings,
			"transactions": snapshot.rows, "net_worth": netWorth(snapshot.grid)}
	}
	if _, _, err := s.authenticate(r); err != nil {
		failure(w, fail(401, "Sign in to download your data."), 401, "")
		return
	}
	now := s.now().UTC()
	w.Header().Set("Content-Disposition", `attachment; filename="nyx-data-`+now.Format(dateLayout)+`.json"`)
	writeJSON(w, 200, object{
		"schema_version": 1, "exported_at": iso(now),
		"account": object{"email": id.email, "created_at": timestamp(user["created_at"]),
			"ai_selection": selection(user), "reminders": reminderSettings, "workspace_preferences": preferences(user)},
		"habits": habits, "nutrition_entries": nutrition, "finance": finance,
	})
}
