"""Shared owner-scoped authoritative ledger snapshot for finance reports."""
from services.finance import sync as finance_sync
from services.firebase.finance.rules import FinanceError


def ledger_snapshot(identity):
    snapshot = finance_sync.get_snapshot(identity["email"], identity["account_id"])
    if snapshot is None:
        raise FinanceError("Sync the ledger first (POST /api/finance/sync).", 409, details={"code": "sync_required"})
    # Retain the legacy response field for older clients; it no longer pins rules.
    return {**snapshot, "rule_set_version": 0}
