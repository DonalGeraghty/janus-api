import unittest
from core.finance.calculations import ledger_rows, ledger_budget_view, cashflow, aggregates


class AuthoritativeLedgerTests(unittest.TestCase):
    def row(self, id, amount, kind="Expense", category="Games", flag="YES", **extra):
        return dict(transaction_id=id, amount_eur=amount, type=kind, category=category,
                    include_provisional_totals=flag, month="2026-01", date="2026-01-02", **{}) | extra

    def test_refunds_and_fund_accounting(self):
        rows = ledger_rows([
            self.row("game", "-100"), self.row("refund", "50", "Refund"),
            self.row("fund", "-100", category="Tax"),
            self.row("receive", "100", "Transfer", "Tax", "NO"),
            self.row("bill", "-100", category="Tax", flag="NO"),
            self.row("unfunded", "-20", category="Tax"),
            self.row("release", "10", "Refund", "Tax"),
            self.row("salary", "1000", "Income", "Salary"),
            self.row("historical", "-5", date=None, description="Transfer to own savings"),
        ])
        totals = ledger_budget_view(rows, None, None)
        self.assertEqual(totals["adjusted_totals"]["net"], "835.00")
        self.assertEqual(totals["sheet_totals"], totals["adjusted_totals"])
        self.assertTrue(totals["provisional"])
        self.assertEqual(cashflow(rows, None, None, "category")[0]["categories"]["Games"], "-55.00")
        self.assertEqual(cashflow(rows, None, None, "category")[0]["categories"]["Tax"], "-110.00")
        self.assertEqual(rows[-1]["derived"]["category"], "Games")
        self.assertEqual(rows[-1]["derived"]["applied_rules"], [])

    def test_invalid_rows_held_for_review(self):
        rows = ledger_rows([self.row("duplicate", "-4"), self.row("duplicate", "-4"),
                            self.row("wrong-sign", "10"), self.row("transfer", "5", "Transfer"),
                            self.row("bad-amount", "NaN"), self.row("bad-month", "-2", month=None)])
        self.assertTrue(all(r["derived"]["excluded"] and r["derived"]["review"] for r in rows))
        self.assertEqual(ledger_budget_view(rows, None, None)["adjusted_totals"]["net"], "0.00")
