"""Deterministic finance calculations over a synced ledger snapshot.

All money math uses Decimal; JSON serialization emits decimal strings with a
documented currency (EUR) and timezone (Europe/Dublin). Periods are whole
calendar months. Missing months are gaps, never zeros. Reports use the authoritative ledger; legacy rule previews remain isolated.
"""

import re
from datetime import date, datetime
from collections import Counter
from decimal import Decimal, InvalidOperation
from zoneinfo import ZoneInfo

from .rule_engine import (
    ACTION_EFFECTS,
    action_value_error,
    active_executable_rules,
    matching_rule_effects,
)


DUBLIN = ZoneInfo("Europe/Dublin")
CENT = Decimal("0.01")
MONTH_RE = re.compile(r"^\d{4}-(0[1-9]|1[0-2])$")

PERIOD_PRESETS = ("this_month", "last_month", "last_3", "last_6", "last_12", "ytd", "all")
BUDGET_TYPES = ("Income", "Expense", "Refund")

TRANSFER_EVENTS = {"internal_transfer", "food_pot_transfer", "savings_transfer",
                   "sinking_contribution_receiving", "sinking_payment_transfer", "sinking_balance_migration"}
INVESTMENT_EVENTS = {"investment_principal_transfer"}
SINKING_PURPOSES = {"apartment_management_fee", "local_property_tax"}
SHARED_SINKING_PURPOSE = "shared_sinking_fund"
RECOGNISED_SINKING_PURPOSES = SINKING_PURPOSES | {SHARED_SINKING_PURPOSE}
SINKING_RELEASE_EVENTS = {"sinking_release", "sinking_unused_refund"}
SINKING_EVENTS = {"sinking_contribution_outgoing", "sinking_contribution_receiving",
                  "sinking_payment_transfer", "covered_sinking_bill", "sinking_balance_migration"} | SINKING_RELEASE_EVENTS
# Integrity safeguards enforced in code regardless of editable rules.
ALWAYS_EXCLUDED_EVENTS = {"confirmed_duplicate", "reverted", "failed"}


def today_dublin():
    return datetime.now(DUBLIN).date()


def _month(today, offset):
    first = today.replace(day=1)
    month = first.month - offset
    year = first.year
    while month <= 0:
        month += 12
        year -= 1
    return f"{year:04d}-{month:02d}"


def month_list(start, end):
    """Inclusive list of YYYY-MM months between two month strings (or None = unbounded)."""
    if start is None and end is None:
        return None
    first = date(int(start[:4]), int(start[5:7]), 1)
    last = date(int(end[:4]), int(end[5:7]), 1)
    months = []
    cursor = first
    while cursor <= last:
        months.append(f"{cursor.year:04d}-{cursor.month:02d}")
        cursor = date(cursor.year + (1 if cursor.month == 12 else 0), 1 if cursor.month == 12 else cursor.month + 1, 1)
    return months


def resolve_period(preset=None, start=None, end=None, today=None):
    """Resolve a preset or explicit whole-month range. Returns (start, end); (None, None) = all time."""
    today = today or today_dublin()
    if preset is None and start is None and end is None:
        preset = "this_month"
    if preset is not None:
        if preset not in PERIOD_PRESETS:
            raise ValueError(f"period must be one of {', '.join(PERIOD_PRESETS)} or start/end months")
        if start is not None or end is not None:
            raise ValueError("use either a period preset or start/end, not both")
        current = f"{today.year:04d}-{today.month:02d}"
        if preset == "this_month":
            return current, current
        if preset == "last_month":
            previous = _month(today, 1)
            return previous, previous
        if preset == "last_3":
            return _month(today, 2), current
        if preset == "last_6":
            return _month(today, 5), current
        if preset == "last_12":
            return _month(today, 11), current
        if preset == "ytd":
            return f"{today.year:04d}-01", current
        return None, None
    if start is None or end is None:
        raise ValueError("supply both start and end months (YYYY-MM)")
    if not MONTH_RE.match(start) or not MONTH_RE.match(end):
        raise ValueError("start and end must be whole months in YYYY-MM format")
    if start > end:
        raise ValueError("start must not be after end")
    return start, end


def _dec(value):
    return Decimal(str(value)) if value is not None else Decimal("0")


def _money(value):
    return format(value.quantize(CENT), "f")


def ledger_rows(rows):
    """Project authoritative ledger fields without interpreting descriptions or rules.

    Ambiguous structural errors are flagged, not repaired. Duplicate IDs are
    held for reconciliation; a known month without an exact day remains usable.
    """
    counts = Counter(r.get("transaction_id") for r in rows if r.get("transaction_id"))
    result = []
    for row in rows:
        kind, category = row.get("type"), row.get("category")
        flag, month = row.get("include_provisional_totals"), row.get("month")
        warnings = []
        try:
            amount = Decimal(str(row.get("amount_eur")))
            if not amount.is_finite() or amount != amount.quantize(CENT):
                raise InvalidOperation
        except (InvalidOperation, ValueError):
            amount = Decimal(0)
            warnings.append("invalid_amount")
        if not row.get("transaction_id"):
            warnings.append("missing_transaction_id")
        elif counts[row["transaction_id"]] > 1:
            warnings.append("duplicate_transaction_id")
        if not month or not MONTH_RE.fullmatch(month):
            warnings.append("invalid_month")
        if kind not in (*BUDGET_TYPES, "Transfer"):
            warnings.append("invalid_type")
        if flag not in ("YES", "NO"):
            warnings.append("invalid_inclusion_flag")
        if flag == "YES" and kind in BUDGET_TYPES and not category:
            warnings.append("missing_category")
        if (kind == "Expense" and amount > 0) or (kind in ("Income", "Refund") and amount < 0):
            warnings.append("invalid_amount_sign")
        if row.get("date") and month and row["date"][:7] != month:
            warnings.append("date_month_mismatch")
        reason = warnings[0] if warnings else (
            "transfer_not_budget" if kind == "Transfer" else
            "sheet_inclusion_not_yes" if flag != "YES" else None)
        if kind == "Transfer" and flag == "YES":
            warnings.append("transfer_inclusion_conflict")
        if not row.get("date") and not reason:
            warnings.append("missing_exact_date")
        effective = amount if reason is None else Decimal(0)
        result.append({**row, "derived": {
            "source": "ledger", "type": kind, "category": category,
            "excluded": reason is not None, "exclusion_reason": reason,
            "review": bool(warnings), "warnings": warnings,
            "applied_rules": [], "rule_id": None, "action": None, "action_value": "",
            "effective_budget_amount_eur": _money(effective),
            "investment_amount_eur": "0.00", "transfer_amount_eur": "0.00",
        }})
    return result


def ledger_provisional(rows):
    return any(r["derived"]["review"] for r in rows)


def ledger_budget_view(rows, start, end):
    scope = _scope(rows, start, end)
    totals = _totals(scope)
    months = sorted({r["month"] for r in rows if r.get("month") and MONTH_RE.fullmatch(r["month"])})
    return {"period": {"start": start, "end": end}, "sheet_totals": totals, "adjusted_totals": totals,
            "reconciliation_bridge": dict.fromkeys(("income", "spending", "refunds", "net"), "0.00"),
            "receipt_conflicts": [], "gaps": [m for m in month_list(start, end) or [] if m not in months],
            "available_months": months, "provisional": ledger_provisional(scope), "currency": "EUR",
            "review_count": sum(r["derived"]["review"] for r in scope),
            "excluded_invalid_count": sum(r["derived"]["review"] and r["derived"]["excluded"] for r in scope)}


def ledger_sinking_status():
    return {"available": False, "provisional": True,
            "reason": "Sinking fund balances require reconciled account balances; budget recognition is recorded in the ledger."}


def derive_rows(rules, rows):
    """Legacy rule dry-run only. Never used by live ledger reporting."""
    active = active_executable_rules(rules)
    derived = []
    for original in rows:
        row = classify_event(original)
        _matches, selected = matching_rule_effects(active, row)
        warning_codes = []
        applied = []
        category_rule = None
        base_type, category = row.get("type"), row.get("category")
        event = row.get("event_type")
        source_recognised = (
            (event == "sinking_contribution_outgoing" and base_type == "Expense")
            or (event in SINKING_RELEASE_EVENTS and base_type == "Refund")
        )
        source_sinking = (
            source_recognised or (event in SINKING_EVENTS and _uncertain_sinking_event(row))
        )
        exclusion_reason = "sheet_inclusion_not_yes" if row.get("include_provisional_totals") != "YES" else None
        for rule in selected:
            action = rule["action"]
            if action_value_error(rule):
                warning_codes.append("invalid_rule_action_value")
                continue
            if action == "exclude":
                exclusion_reason = exclusion_reason or "rule_exclusion"
            elif action == "classify":
                if source_sinking or event in SINKING_EVENTS | TRANSFER_EVENTS | INVESTMENT_EVENTS:
                    warning_codes.append("source_accounting_preserved")
                    continue
                base_type, separator, assigned_category = rule["action_value"].partition(":")
                if separator:
                    category = assigned_category.strip()
            elif action == "set_category":
                if source_sinking:
                    warning_codes.append("source_accounting_preserved")
                    continue
                category_rule = rule
            elif action in ("allocate", "reverse"):
                amount = _dec(row.get("amount_eur"))
                eligible = not source_sinking and (
                    (action == "allocate" and event == "covered_sinking_bill"
                     and row.get("fund_purpose") in SINKING_PURPOSES and amount < 0)
                    or (action == "reverse" and event in SINKING_RELEASE_EVENTS
                        and row.get("fund_purpose") in RECOGNISED_SINKING_PURPOSES and amount > 0)
                )
                if not eligible:
                    warning_codes.append("source_accounting_preserved" if source_sinking else "rule_context_not_supported")
                    continue
            applied.append(rule)

        # Category rules override any compound classification regardless of priority.
        if category_rule:
            category = category_rule["action_value"]
        derived.append({
            **row,
            "derived": {
                "excluded": exclusion_reason is not None,
                "exclusion_reason": exclusion_reason,
                "applied_rules": [{key: r.get(key, "") for key in ("rule_id", "action", "action_value")} for r in applied],
                "review": any(code != "source_accounting_preserved" for code in warning_codes)
                or any(r["action"] == "flag" for r in applied),
                "warnings": list(dict.fromkeys(warning_codes)),
                "type": base_type,
                "category": category,
            },
        })
    return canonicalize(derived)


def _receipt_groups(rows):
    """Within a receipt group, count the economic total once: if one row equals the
    group's signed total (the full receipt), the allocation rows are duplicates."""
    groups = {}
    for row in rows:
        group = row.get("receipt_group_id")
        if group and not row["derived"]["excluded"]:
            groups.setdefault(group, []).append(row)
    duplicates = set()
    conflicts = []
    for group, members in groups.items():
        if len(members) < 2:
            continue
        total = sum(_dec(r.get("amount_eur")) for r in members)
        for candidate in members:
            others = sum(_dec(r.get("amount_eur")) for r in members if r is not candidate)
            if candidate.get("review_status") != "Allocation" and all(r.get("review_status") == "Allocation" for r in members if r is not candidate) and _dec(candidate.get("amount_eur")) == others:
                duplicates.update(id(r) for r in members if r is not candidate)
                conflicts.append(f"receipt group {group}: full receipt counted once; {len(members) - 1} allocation row(s) not double counted")
                break
        else:
            if len({(1 if _dec(r.get("amount_eur")) > 0 else -1) for r in members}) > 1:
                conflicts.append(f"receipt group {group}: conflicting allocations held for review")
    return duplicates, conflicts


def _uncertain_sinking_event(row):
    return row.get("event_inferred", False) or row.get("recognition_status") == "unknown"


def _sinking_walk(rows):
    """Track only evidenced recognised contributions, in chronological order.

    The Sheet has no verified opening balance or structured bill-allocation links.
    An inferred bill is therefore an uncertainty barrier: do not reuse any earlier
    recognised balance for subsequent automatic adjustments. Explicit structured
    events may allocate only against contributions observed in this walk. This is
    a conservative recognised balance, not a bank or actual pot balance.
    """
    events = sorted(
        (r for r in rows if r.get("event_type") in SINKING_EVENTS
         and r.get("event_type") not in ALWAYS_EXCLUDED_EVENTS),
        key=lambda r: (r.get("date") or "", r.get("row") or 0),
    )
    verified = dict.fromkeys(RECOGNISED_SINKING_PURPOSES, Decimal("0"))
    covered_by_row = {}
    months = {}

    def consume(purpose, amount):
        pools = (purpose, SHARED_SINKING_PURPOSE) if purpose in SINKING_PURPOSES else (purpose,)
        matched = Decimal("0")
        for pool in pools:
            covered = min(amount - matched, verified[pool])
            verified[pool] -= covered
            matched += covered
        return matched

    for row in events:
        event = row["event_type"]
        d = row["derived"]
        purpose = row.get("fund_purpose")
        amount = _dec(row.get("amount_eur"))
        uncertain = _uncertain_sinking_event(row)
        if purpose not in RECOGNISED_SINKING_PURPOSES:
            continue
        if d["excluded"] and d["exclusion_reason"] != "sheet_inclusion_not_yes":
            continue

        month = row.get("month") or "unknown"
        entry = months.setdefault(month, dict.fromkeys(("contributions", "covered", "released", "bills"), Decimal("0")))
        if event == "covered_sinking_bill" and purpose in SINKING_PURPOSES and amount < 0:
            entry["bills"] -= amount
            if uncertain or d["excluded"]:
                # An already apportioned or excluded bill may have used recognition
                # from earlier rows. Only the matching purpose and shared pool are at risk.
                verified[purpose] = verified[SHARED_SINKING_PURPOSE] = Decimal("0")
                continue
            covered = consume(purpose, -amount)
            entry["covered"] += covered
            covered_by_row[id(row)] = covered
        elif not d["excluded"] and event == "sinking_contribution_outgoing" and amount < 0:
            if not uncertain or row.get("type") == "Expense":
                entry["contributions"] -= amount
                # Source Expense confirms budget recognition. Text alone cannot
                # establish a funding link for later automatic bill adjustments.
                if not uncertain:
                    verified[purpose] -= amount
        elif event in SINKING_RELEASE_EVENTS and amount > 0:
            if row.get("type") == "Refund" and uncertain and purpose == SHARED_SINKING_PURPOSE:
                # The Sheet already posted a refund without identifying the pool.
                # Preserve it in the budget while preventing later reuse of uncertain funds.
                verified = dict.fromkeys(verified, Decimal("0"))
                if not d["excluded"]:
                    entry["released"] += amount
            elif row.get("type") == "Refund" or (not uncertain and not d["excluded"]):
                reversal = consume(purpose, amount)
                covered_by_row[id(row)] = reversal
                if not d["excluded"]:
                    entry["released"] += amount if row.get("type") == "Refund" else reversal

    # The current Sheet schema has no verified opening-balance evidence.
    return covered_by_row, sum(verified.values(), Decimal("0")), months, False


def sinking_ledger(rows):
    """Stateful recognised-balance ledger for the sinking fund across all history.

    Only apartment management fee and LPT purposes qualify. The opening recognised
    balance is not verifiable from the ledger alone, so results are provisional:
    inferred bills do not trigger automatic allocations; uncertain prior recognition
    is not reused. The balance is a conservative estimate, not the bank balance.
    """
    _covered, balance, months, opening_verified = _sinking_walk(rows)
    return {
        "opening_verified": opening_verified,
        "provisional": not opening_verified,
        "current_recognised_balance": _money(balance),
        "months": {m: {k: _money(v) for k, v in e.items()} for m, e in sorted(months.items())},
    }


def classify_event(original):
    """Recognise explicit ledger evidence; ambiguous funding never assumes coverage."""
    row = dict(original)
    status = str(row.get("review_status") or "").strip().lower()
    if status == "confirmed duplicate" or (status == "resolved duplicate" and row.get("include_provisional_totals") != "YES"):
        row["event_type"] = "confirmed_duplicate"
    elif status in ("reverted", "failed"):
        row["event_type"] = status
    if row.get("event_type"):
        return row

    description = str(row.get("description") or "").lower()
    text = " ".join(str(row.get(k) or "") for k in ("description", "merchant", "category", "notes", "source_references")).lower()
    amount = _dec(row.get("amount_eur"))
    kind = row.get("type")
    event = None
    purpose = None
    if "sinking fund" in text or "sinking balance migration" in text:
        if kind == "Transfer" and ("sinking balance migration" in text or "sinking fund migration" in text):
            event = "sinking_balance_migration"
        elif ("unused" in text and amount > 0
              and (kind == "Refund" or (kind == "Transfer" and "refund" in text))):
            event = "sinking_unused_refund"
            purpose = SHARED_SINKING_PURPOSE
        elif "release" in text and amount > 0 and kind in ("Transfer", "Refund"):
            event = "sinking_release"
            purpose = SHARED_SINKING_PURPOSE
        elif (kind == "Expense" and amount < 0
              and ("management fee" in text or "local property tax" in text or re.search(r"\blpt\b", text))
              and any(marker in text for marker in ("paid from sinking fund", "funded by sinking fund",
                                                    "funded from sinking fund", "unfunded portion", "already apportioned"))):
            event = "covered_sinking_bill"
            purpose = "apartment_management_fee" if "management fee" in text else "local_property_tax"
        elif ((kind == "Transfer" and amount != 0 or kind == "Expense" and amount < 0)
              and ("sinking fund" in description or row.get("category") == "Sinking Fund"
                   or (kind == "Expense" and row.get("category") == "Tax"))
              and ("contribution" in text or "allocation" in text or "transfer to sinking fund" in text
                   or (row.get("category") == "Sinking Fund" and kind == "Expense"))):
            event = "sinking_contribution_outgoing" if amount < 0 else "sinking_contribution_receiving"
            purpose = SHARED_SINKING_PURPOSE
        elif kind == "Transfer":
            event = "sinking_payment_transfer"
    elif kind == "Transfer":
        event = "investment_principal_transfer" if "degiro" in text or "dejiro" in text else "internal_transfer"
    if event is None:
        event = {"Income": "external_income", "Expense": "ordinary_expense",
                 "Refund": "merchant_refund_or_reimbursement"}.get(kind)
    if event:
        row["event_type"] = event
        row["event_inferred"] = True
        if (event == "covered_sinking_bill" or event in SINKING_RELEASE_EVENTS
                or (event == "sinking_contribution_outgoing" and kind != "Expense")):
            row.setdefault("recognition_status", "unknown")
    if purpose:
        row["fund_purpose"] = purpose
    return row


def canonicalize(rows):
    """Compute a single effective budget amount for all downstream consumers."""
    # Check source identity before evaluating exclusions so an editable rule
    # cannot decide which of two conflicting source rows is valid.
    by_id = {}
    for row in rows:
        d = row["derived"]
        tid = row.get("transaction_id")
        if row.get("event_type") in ALWAYS_EXCLUDED_EVENTS or row.get("amount_eur") is None or not row.get("date") or not row.get("month") or not tid:
            d.update(excluded=True, review=True, exclusion_reason="invalid_or_excluded_event")
        elif row.get("include_provisional_totals") == "YES":
            by_id.setdefault(tid, []).append(row)
    for members in by_id.values():
        if len(members) < 2:
            continue
        signatures = {
            tuple(row.get(key) for key in ("date", "month", "amount_eur", "type", "account", "description",
                                          "category", "merchant", "event_type", "fund_purpose", "event_inferred",
                                          "recognition_status", "receipt_group_id"))
            for row in members
        }
        duplicates = members if len(signatures) > 1 else members[1:]
        reason = "conflicting_transaction_id" if len(signatures) > 1 else "duplicate_transaction_id"
        for row in duplicates:
            row["derived"].update(excluded=True, review=True, exclusion_reason=reason)
    duplicates, _ = _receipt_groups(rows)
    for row in rows:
        if id(row) in duplicates:
            row["derived"].update(excluded=True, exclusion_reason="receipt_allocation_duplicate")
    covered, _, _, _ = _sinking_walk(rows)
    for row in rows:
        d = row["derived"]
        event = row.get("event_type")
        amount = _dec(row.get("amount_eur"))
        effective = Decimal("0")
        investment = transfer = Decimal("0")
        source_type = row.get("type")
        uncertain = _uncertain_sinking_event(row)
        category = d["category"]
        matched_balance = covered.get(id(row), Decimal("0"))

        def review(reason):
            d["review"] = True
            if reason not in d["warnings"]:
                d["warnings"].append(reason)

        if not d["excluded"]:
            if event in TRANSFER_EVENTS:
                d["type"] = "Transfer"
                transfer = amount
            elif event in INVESTMENT_EVENTS:
                d["type"] = "Transfer"
                investment = amount
            elif (event == "sinking_contribution_outgoing"
                  and row.get("fund_purpose") in RECOGNISED_SINKING_PURPOSES
                  and amount < 0):
                if uncertain and source_type != "Expense":
                    d.update(type=source_type, category=category)
                    review("sinking_contribution_requires_ledger_recognition")
                    if source_type == "Transfer":
                        transfer = amount
                else:
                    d.update(type="Expense", category=category)
                    effective = amount
            elif event == "covered_sinking_bill" and row.get("fund_purpose") in SINKING_PURPOSES and amount < 0:
                d["type"] = "Expense"
                # Notes alone cannot distinguish the full bill from an already
                # apportioned unfunded expense. Never discount that source row again.
                effective = amount + matched_balance
                review("sinking_opening_balance_unverified")
                if uncertain:
                    review("sinking_bill_allocation_requires_ledger_evidence")
            elif event in SINKING_RELEASE_EVENTS and amount > 0 and row.get("fund_purpose") in RECOGNISED_SINKING_PURPOSES:
                if source_type == "Refund":
                    d.update(type="Refund", category=category)
                    effective = amount
                elif uncertain:
                    d.update(type=source_type, category=category)
                    if source_type == "Transfer":
                        transfer = amount
                    review("sinking_release_requires_ledger_recognition")
                else:
                    d.update(type="Refund", category=category)
                    effective = matched_balance
                if source_type != "Refund" and not uncertain and amount > matched_balance:
                    review("unrecognised_release_amount")
            elif d["type"] in BUDGET_TYPES:
                effective = amount
        elif event == "covered_sinking_bill" and d.get("exclusion_reason") == "sheet_inclusion_not_yes":
            review("sinking_bill_allocation_requires_ledger_evidence")
        if d["excluded"]:
            d.update(type=source_type, category=row.get("category"))
        applied = []
        for rule in d["applied_rules"]:
            action = rule["action"]
            if action == "flag" or (action == "exclude" and d["exclusion_reason"] == "rule_exclusion"):
                applied.append(rule)
            elif not d["excluded"] and (action in ("classify", "set_category")
                                        or (action in ("allocate", "reverse") and matched_balance)):
                applied.append(rule)
        outcome = next((r for r in applied if ACTION_EFFECTS[r["action"]] == "accounting"), applied[0] if applied else None)
        d.update(applied_rules=applied, rule_id=outcome["rule_id"] if outcome else None,
                 action=outcome["action"] if outcome else None, action_value=outcome["action_value"] if outcome else "",
                 effective_budget_amount_eur=_money(effective), investment_amount_eur=_money(investment),
                 transfer_amount_eur=_money(transfer))
    return rows


def _scope(rows, start, end):
    months = None if start is None else set(month_list(start, end))
    return [r for r in rows if months is None or r.get("month") in months]


def _totals(rows, adjusted=True):
    totals = dict.fromkeys(("income", "spending", "refunds", "transfers", "investment"), Decimal("0"))
    count = 0
    for row in rows:
        d = row["derived"]
        if adjusted:
            totals["transfers"] += _dec(d["transfer_amount_eur"])
            totals["investment"] += _dec(d["investment_amount_eur"])
            if d["excluded"]:
                continue
            amount, kind = _dec(d["effective_budget_amount_eur"]), d["type"]
        else:
            if row.get("include_provisional_totals") != "YES" or row.get("amount_eur") is None:
                continue
            amount, kind = _dec(row["amount_eur"]), row.get("type")
        key = {"Income": "income", "Expense": "spending", "Refund": "refunds"}.get(kind)
        if key:
            totals[key] += amount
            count += 1
    totals["net"] = totals["income"] + totals["spending"] + totals["refunds"]
    return {k: _money(v) for k,v in totals.items()} | {"rows": count}


def budget_view(derived_rows, start, end):
    scope = _scope(derived_rows, start, end)
    sheet, adjusted = _totals(scope, False), _totals(scope)
    months = sorted({r["month"] for r in derived_rows if r.get("month")})
    _, conflicts = _receipt_groups(scope)
    return {"period": {"start": start, "end": end}, "sheet_totals": sheet, "adjusted_totals": adjusted,
            "reconciliation_bridge": {k: _money(_dec(adjusted[k]) - _dec(sheet[k])) for k in ("income", "spending", "refunds", "net")},
            "receipt_conflicts": conflicts, "gaps": [m for m in month_list(start, end) or [] if m not in months],
            "available_months": months, "provisional": sinking_ledger(derived_rows)["provisional"], "currency": "EUR"}


def _budget_rows(rows, start, end):
    return [r for r in _scope(rows, start, end) if not r["derived"]["excluded"] and r["derived"]["type"] in BUDGET_TYPES]


def cashflow(derived_rows, start, end, by="month"):
    if by == "month":
        return [{"month": r["month"], "net": r["net"]} for r in trends(derived_rows, start, end)]
    if by == "breakdown":
        months = {}
        for row in _budget_rows(derived_rows, start, end):
            d = row["derived"]
            group = months.setdefault(row["month"], {})
            key = (d["type"], d.get("category") or "Uncategorised")
            group[key] = group.get(key, Decimal("0")) + _dec(d["effective_budget_amount_eur"])
        return [{"month": month, "items": [
            {"type": kind, "category": category, "amount_eur": _money(amount)}
            for (kind, category), amount in sorted(groups.items())
        ]} for month, groups in sorted(months.items())]
    groups = {}
    for row in _budget_rows(derived_rows, start, end):
        d = row["derived"]
        group = groups.setdefault(row.get("month") or "unknown", {})
        key = d.get("category") or "Uncategorised"
        group[key] = group.get(key, Decimal("0")) + _dec(d["effective_budget_amount_eur"])
    return [{"month": m, "categories": {k: _money(v) for k,v in sorted(g.items())}} for m,g in sorted(groups.items())]


def aggregates(derived_rows, start, end, field):
    totals = {}
    for row in _budget_rows(derived_rows, start, end):
        d = row["derived"]
        key = (d.get(field) if field == "category" else row.get(field)) or "Unknown"
        amount, count = totals.get(key, (Decimal("0"), 0))
        totals[key] = (amount + _dec(d["effective_budget_amount_eur"]), count + 1)
    return [{"name": k, "total": _money(v), "count": n} for k,(v,n) in sorted(totals.items(), key=lambda item: item[1][0])]


def trends(derived_rows, start, end):
    groups = {}
    for row in _budget_rows(derived_rows, start, end):
        groups.setdefault(row.get("month") or "unknown", []).append(row)
    return [{"month": m, **{k: v for k,v in _totals(rows).items() if k in ("income","spending","refunds","net")}} for m,rows in sorted(groups.items())]


def parse_net_worth(snapshot_grid):
    """Parse the `snapshot` tab. Returns available=False when the schema is not recognized;
    subtotal rows are never added to individual holdings (no double counting)."""
    if not snapshot_grid:
        return {"available": False, "reason": "no snapshot tab"}
    header = [str(c).strip().lower() if c is not None else "" for c in snapshot_grid[0]]
    def col(*names):
        for name in names:
            if name in header:
                return header.index(name)
        return None
    # The production snapshot has one row per date and holdings in columns.
    asset_names = ("supersaver", "boi goalsaver", "boi current account", "revolut", "monzo",
                   "pension mercer workday", "pension efx new ireland", "pension sie zurich",
                   "dejiro", "apartment value")
    if "mortgage (owed)" in header and "date" in header:
        from .sheets import parse_date, parse_money
        history, warnings = [], []
        seen_dates = set()
        for index, row in enumerate(snapshot_grid[1:], 2):
            cells = list(row) + [None] * max(0, len(header) - len(row))
            day = parse_date(cells[header.index("date")])
            if not day:
                continue
            if day in seen_dates:
                warnings.append(f"row {index}: duplicate snapshot date {day}")
                history = [h for h in history if h["date"] != day]
                continue
            seen_dates.add(day)
            def value(name):
                amount = parse_money(cells[header.index(name)]) if name in header else None
                return amount if amount is not None and amount.is_finite() else None
            holdings = {name: value(name) for name in asset_names}
            mortgage = value("mortgage (owed)")
            missing = [name for name, amount in holdings.items() if amount is None]
            if mortgage is None:
                missing.append("mortgage (owed)")
            for subtotal, names in (("cash totals", asset_names[:5]), ("pension totals", asset_names[5:8])):
                total = value(subtotal)
                if total is not None and all(holdings[n] is not None for n in names):
                    if abs(total - sum(holdings[n] for n in names)) > CENT:
                        warnings.append(f"row {index}: {subtotal} does not match holdings")
            if missing:
                warnings.append(f"row {index}: incomplete snapshot: {', '.join(missing)}")
                continue
            assets = sum(holdings.values(), Decimal("0"))
            history.append({"date": day, "assets": _money(assets), "liabilities": _money(-abs(mortgage)),
                            "net": _money(assets - abs(mortgage))})
        history.sort(key=lambda h: h["date"])
        if not history:
            return {"available": False, "reason": "no complete dated balances", "warnings": warnings}
        return {"available": True, "latest": history[-1], "history": history, "currency": "EUR",
                "warnings": warnings, "provisional": bool(warnings)}
    date_col, amount_col = col("date"), col("amount eur", "balance eur", "amount", "balance")
    type_col, label_col = col("type"), col("item", "holding", "account", "description", "name")
    subtotal_col = col("subtotal", "is subtotal")
    if date_col is None or amount_col is None:
        return {"available": False, "reason": "snapshot tab missing Date or amount column"}
    from .sheets import parse_date, parse_money
    per_date = {}
    for row in snapshot_grid[1:]:
        cells = list(row) + [""] * (len(header) - len(row))
        day = parse_date(cells[date_col])
        amount = parse_money(cells[amount_col])
        if day is None or amount is None:
            continue
        label = str(cells[label_col]).strip().lower() if label_col is not None and cells[label_col] else ""
        is_subtotal = subtotal_col is not None and str(cells[subtotal_col]).strip().upper() == "YES" or label.startswith("total")
        kind = str(cells[type_col]).strip().lower() if type_col is not None and cells[type_col] else ""
        entry = per_date.setdefault(day, {"assets": Decimal("0"), "liabilities": Decimal("0")})
        if is_subtotal:
            continue
        if "liab" in kind:
            entry["liabilities"] += abs(amount)
        else:
            entry["assets"] += amount
    if not per_date:
        return {"available": False, "reason": "no dated balances parsed"}
    history = [{"date": d, "assets": _money(e["assets"]), "liabilities": _money(-e["liabilities"]),
                "net": _money(e["assets"] - e["liabilities"])} for d, e in sorted(per_date.items())]
    latest = history[-1]
    return {"available": True, "latest": latest, "history": history, "currency": "EUR"}
