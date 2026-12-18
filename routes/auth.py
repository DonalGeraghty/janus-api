"""Registration, login, profile, and shared-account deletion endpoints."""

from flask import Blueprint, jsonify, request

from core.auth_service import (
    decode_access_token,
    login_user,
    register_user,
    verify_password,
)
from services.firebase_service import delete_user_account, get_user_record_for_account_deletion
from services.firebase.account_state import account_id_matches
from services.firebase.users import WORKSPACE_IDS, save_workspace_preference, workspace_preferences
from core.request_auth import authenticated_identity, bearer_token
from services.account_export import build_account_export
from services.firebase.finance.rules import FinanceError
from services.firebase.habits import HabitError
from services.logging_service import get_flask_app_logger


logger = get_flask_app_logger()
blueprint = Blueprint("auth", __name__)


@blueprint.post("/api/auth/register")
def auth_register():
    data = request.get_json(silent=True) or {}
    if not isinstance(data, dict):
        return jsonify(status="error", error="Invalid request"), 400
    payload, error, _ = register_user(data.get("email"), data.get("password"))

    if error == "invalid_email":
        return jsonify(status="error", error="Invalid email"), 400
    if error == "weak_password":
        return jsonify(status="error", error="Password must be at least 8 characters"), 400
    if error == "exists":
        return jsonify(status="error", error="An account with this email already exists"), 409
    if error:
        return jsonify(status="error", error="Registration failed"), 500

    return jsonify(
        status="success",
        token=payload["token"],
        user={
            "email": payload["email"],
            "account_id": payload["account_id"],
            "workspace_preferences": workspace_preferences(payload),
        },
    ), 201


@blueprint.post("/api/auth/login")
def auth_login():
    data = request.get_json(silent=True) or {}
    if not isinstance(data, dict):
        return jsonify(status="error", error="Invalid email or password"), 401
    payload, error, _ = login_user(data.get("email"), data.get("password"))
    if error:
        return jsonify(status="error", error="Invalid email or password"), 401

    return jsonify(
        status="success",
        token=payload["token"],
        user={
            "email": payload["email"],
            "account_id": payload["account_id"],
            "workspace_preferences": workspace_preferences(payload),
        },
    )


@blueprint.get("/api/auth/me")
def auth_me():
    identity = authenticated_identity(include_workspace_preferences=True)
    if not identity:
        return jsonify(status="error", error="Unauthorized"), 401
    return jsonify(
        status="success",
        user={
            "email": identity["email"],
            "account_id": identity["account_id"],
            "workspace_preferences": workspace_preferences(identity),
        },
    )


@blueprint.put("/api/user/workspaces/<workspace>")
def workspace_preference_put(workspace):
    identity = authenticated_identity()
    if not identity:
        return jsonify(status="error", error="Unauthorized"), 401
    data = request.get_json(silent=True)
    if (workspace not in WORKSPACE_IDS or not isinstance(data, dict)
            or set(data) != {"enabled"} or type(data["enabled"]) is not bool):
        return jsonify(status="error", error="Invalid workspace preference"), 400

    saved, error, preferences = save_workspace_preference(
        identity["email"], workspace, data["enabled"], identity["account_id"],
    )
    if not saved:
        if error in {"not_found", "account_mismatch", "account_deleting"}:
            return jsonify(status="error", error="Unauthorized"), 401
        return jsonify(status="error", error="Could not save workspace preference"), 503
    return jsonify(status="success", workspace_preferences=preferences)


@blueprint.get("/api/auth/account/export")
def auth_account_export():
    identity = authenticated_identity()
    if not identity:
        response = jsonify(status="error", error="Sign in to download your data.")
        response.status_code = 401
    else:
        try:
            data = build_account_export(identity["email"], identity["account_id"])
            response = jsonify(data)
            date = data["exported_at"][:10]
            response.headers["Content-Disposition"] = f'attachment; filename="nyx-data-{date}.json"'
        except (FinanceError, HabitError) as error:
            response = jsonify(status="error", error=str(error))
            response.status_code = error.status
    response.headers["Cache-Control"] = "no-store"
    return response


@blueprint.delete("/api/auth/account")
def auth_delete_account():
    # Deletion must remain resumable while the account is tombstoned, so use
    # the deletion-aware lookup rather than the normal request identity helper.
    identity = decode_access_token(bearer_token())
    if not identity:
        return jsonify(status="error", error="Unauthorized"), 401
    email = identity["email"]
    user = get_user_record_for_account_deletion(email)
    if (
        not user
        or not account_id_matches(identity["account_id"], user)
    ):
        return jsonify(status="error", error="Unauthorized"), 401

    data = request.get_json(silent=True) or {}
    if not isinstance(data, dict):
        return jsonify(status="error", error="Invalid request"), 400
    password = data.get("password")
    if not isinstance(password, str) or not password:
        return jsonify(status="error", error="Password is required"), 400

    if not verify_password(password, user.get("password_hash")):
        return jsonify(status="error", error="Invalid password"), 401

    deleted, error = delete_user_account(email, identity["account_id"])
    if not deleted:
        logger.error("Could not delete account %s: %s", email, error)
        return jsonify(status="error", error="Could not delete account"), 500

    return jsonify(status="success")
