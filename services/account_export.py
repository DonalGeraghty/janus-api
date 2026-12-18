"""Build a portable export for one active Nyx account."""

from datetime import datetime, timezone

from core.finance.calculations import ledger_rows, parse_net_worth
from services.ai_catalog import selection_from_user_record
from services.finance.sync import get_snapshot
from services.firebase.account_state import account_id_matches
from services.firebase.finance.connections import FinanceConnectionError
from services.firebase.finance.rules import FinanceError, list_history, list_rules
from services.firebase.habits import export_habits
from services.firebase.nutrition import list_nutrition_entries
from services.firebase.push import get_push_settings
from services.firebase.users import get_user_record, workspace_preferences


def build_account_export(email, account_id):
    user = get_user_record(email)
    if not user or not account_id_matches(account_id, user):
        raise FinanceError("Sign in to download your data.", 401)

    habits = export_habits(email, account_id)
    ok, _, nutrition = list_nutrition_entries(email, limit=None, account_id=account_id)
    if not ok:
        raise FinanceError("Could not export your nutrition history. Try again.", 503)
    ok, _, reminders = get_push_settings(email, account_id)
    if not ok:
        raise FinanceError("Could not export your reminder settings. Try again.", 503)

    # Read history first so a concurrent version change can be detected before exporting.
    history = list_history(email, account_id, include_snapshots=True)
    rules = list_rules(email, account_id, include_deleted=True)
    if history["rule_set_version"] != rules["rule_set_version"]:
        raise FinanceError("Your finance rules changed. Try the download again.", 409)

    finance = {**rules, "rule_history": history["history"], "ledger_included": False}
    try:
        snapshot = get_snapshot(email, account_id)
    except FinanceConnectionError:
        snapshot = None
    if snapshot is not None:
        finance["ledger_included"] = True
        finance["ledger"] = {
            "snapshot_id": snapshot["snapshot_id"],
            "workbook_id": snapshot["workbook_id"],
            "imported_at": snapshot["fetched_at"],
            "coverage": snapshot["coverage"],
            "warnings": snapshot["warnings"],
            "transactions": ledger_rows(snapshot["rows"]),
            "net_worth": parse_net_worth(snapshot.get("snapshot_grid")),
        }

    current = get_user_record(email)
    if not current or not account_id_matches(account_id, current):
        raise FinanceError("Sign in to download your data.", 401)
    created_at = user.get("created_at")
    return {
        "schema_version": 1,
        "exported_at": datetime.now(timezone.utc).isoformat(),
        "account": {
            "email": email,
            "created_at": created_at.isoformat() if isinstance(created_at, datetime) else created_at,
            "ai_selection": selection_from_user_record(user),
            "reminders": reminders,
            "workspace_preferences": workspace_preferences(user),
        },
        "habits": habits,
        "nutrition_entries": nutrition,
        "finance": finance,
    }
