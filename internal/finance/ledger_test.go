package finance

import "testing"

func TestLedgerTotalsExcludeTransfersAndOffsetRefunds(t *testing.T) {
	rows := []object{
		{"transaction_id": "1", "type": "Income", "month": "2026-12", "date": "2026-12-01", "category": "Salary", "amount_eur": "1000", "include_provisional_totals": "YES"},
		{"transaction_id": "2", "type": "Expense", "month": "2026-12", "date": "2026-12-01", "category": "Food", "amount_eur": "-100", "include_provisional_totals": "YES"},
		{"transaction_id": "3", "type": "Refund", "month": "2026-12", "date": "2026-12-01", "category": "Food", "amount_eur": "20", "include_provisional_totals": "YES"},
		{"transaction_id": "4", "type": "Transfer", "month": "2026-12", "date": "2026-12-01", "category": "Savings", "amount_eur": "-50", "include_provisional_totals": "YES"},
	}
	totals := Totals(Rows(rows))
	for key, want := range map[string]string{"income": "1000.00", "spending": "-100.00", "refunds": "20.00", "net": "920.00"} {
		if got := totals[key]; got != want {
			t.Errorf("%s = %v; want %s", key, got, want)
		}
	}
	if got := totals["rows"]; got != 3 {
		t.Errorf("rows = %v; want 3", got)
	}
}
