"""Read-only food data for external LLM clients (not ordinary Nyx sessions)."""
import hashlib
import secrets
from datetime import date, datetime, time, timedelta, timezone
from zoneinfo import ZoneInfo

from flask import Blueprint, jsonify, request
from firebase_admin import firestore
from google.cloud.firestore_v1.base_query import FieldFilter

from core.request_auth import authenticated_identity, bearer_token
from services.firebase import db_state
from services.firebase.account_state import ACCOUNT_DELETION_FIELD, account_id_matches
from services.firebase.nutrition import list_nutrition_entries

blueprint = Blueprint("external_llm_nutrition", __name__)
BASE = "/api/v1/external-llm/nutrition"
MANAGE = "/api/user/external-llm-nutrition-token"
FIELD = "external_llm_nutrition_token_hash"
DUBLIN = ZoneInfo("Europe/Dublin")


@blueprint.after_request
def no_cache(response):
    response.headers["Cache-Control"] = "no-store"
    return response


def error(message, status):
    return jsonify(status="error", error=message), status


def digest(token):
    return hashlib.sha256(token.encode()).hexdigest()


def live(row, identity):
    return bool(row and not row.get(ACCOUNT_DELETION_FIELD)
                and account_id_matches(identity["account_id"], row))


def token_state(identity, action, value=None):
    """Keep the hash on the account itself so account deletion removes it."""
    email = identity["email"].strip().lower()
    if db_state.users_collection_ref is not None:
        ref = db_state.users_collection_ref.document(email)

        @firestore.transactional
        def operate(transaction):
            snapshot = ref.get(transaction=transaction)
            row = snapshot.to_dict() if snapshot.exists else None
            if not live(row, identity):
                return None
            if action != "read":
                transaction.update(ref, {FIELD: value})
                return bool(value)
            return bool(row.get(FIELD))

        return operate(db_state.db.transaction())

    with db_state.memory_lock:
        row = db_state.auth_users_memory.get(email)
        if not live(row, identity):
            return None
        if action != "read":
            row[FIELD] = value
        return bool(row.get(FIELD))


@blueprint.route(MANAGE, methods=["GET", "POST", "DELETE"])
def manage_token():
    identity = authenticated_identity()
    if not identity:
        return error("Unauthorized", 401)
    token = "nyx_nut_" + secrets.token_urlsafe(32) if request.method == "POST" else None
    action = "read" if request.method == "GET" else "write"
    try:
        active = token_state(identity, action, digest(token) if token else None)
    except Exception:
        return error("Token storage unavailable", 503)
    if active is None:
        return error("Unauthorized", 401)
    body = {"active": active, "scope": "nutrition:read"}
    if token:
        body["token"] = token
    return jsonify(body)


def external_identity():
    token = bearer_token()
    if not token or not token.startswith("nyx_nut_") or len(token) != 51:
        return None
    hashed = digest(token)
    if db_state.users_collection_ref is not None:
        matches = db_state.users_collection_ref.where(
            filter=FieldFilter(FIELD, "==", hashed)
        ).limit(2).stream()
        rows = [(doc.id, doc.to_dict()) for doc in matches]
    else:
        with db_state.memory_lock:
            rows = [(email, dict(row)) for email, row in db_state.auth_users_memory.items()
                    if row.get(FIELD) == hashed]
    if len(rows) != 1:
        return None
    email, row = rows[0]
    if row.get(ACCOUNT_DELETION_FIELD) or not row.get("account_id"):
        return None
    return {"email": email, "account_id": row["account_id"]}


def day_summary(identity, day, include_entries=True):
    start = datetime.combine(day, time.min, tzinfo=DUBLIN).astimezone(timezone.utc)
    end = datetime.combine(day + timedelta(days=1), time.min, tzinfo=DUBLIN).astimezone(timezone.utc)
    ok, _, entries = list_nutrition_entries(
        email=identity["email"], account_id=identity["account_id"],
        start_value=start, end_value=end, limit=501,
    )
    if not ok:
        raise RuntimeError("Nutrition unavailable")
    if len(entries) > 500:
        raise OverflowError("Too many entries")
    result = {
        "date": day.isoformat(), "timezone": "Europe/Dublin",
        "entry_count": len(entries),
        "data_status": "available" if entries else "no_entries",
        "totals": {
            "calories": sum(row["total_calories"] for row in entries),
            "protein_g": round(sum(row["total_protein_g"] for row in entries), 1),
        },
    }
    if include_entries:
        result["entries"] = [
            {key: row[key] for key in ("id", "eaten_at", "items", "total_calories", "total_protein_g")}
            for row in entries
        ]
    return result


@blueprint.get(BASE + "/daily")
@blueprint.get(BASE + "/today")
@blueprint.get(BASE + "/history")
def external_nutrition():
    """External LLMs consume recorded food only; no AI calls or mutations."""
    try:
        identity = external_identity()
        if not identity:
            return error("Unauthorized", 401)
        if request.path.endswith("/history"):
            first = date.fromisoformat(request.args.get("start", ""))
            last = date.fromisoformat(request.args.get("end", ""))
            days = (last - first).days + 1
            if not 1 <= days <= 31:
                return error("History requires 1–31 inclusive days", 400)
            result = {"days": [day_summary(identity, first + timedelta(days=i), False)
                               for i in range(days)]}
        else:
            day = (datetime.now(DUBLIN).date() if request.path.endswith("/today")
                   else date.fromisoformat(request.args.get("date", "")))
            result = day_summary(identity, day)
        # Recheck after reading, in case the key was rotated/revoked during the request.
        if external_identity() != identity:
            return error("Unauthorized", 401)
        return jsonify(result)
    except ValueError:
        return error("Use YYYY-MM-DD dates", 400)
    except OverflowError:
        return error("Daily entry limit exceeded", 422)
    except Exception:
        return error("Nutrition unavailable", 503)
