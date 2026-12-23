package main

import (
	"context"
	"errors"
	cliFlags "flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const demoEmail, demoPassword = "demo@minerva.local", "minerva-demo"
const demoWorkbook = "synthetic-local-demo-workbook"

func demoGrids(now time.Time) ([][]any, [][]any) {
	today := habitDay(now, dublin)
	first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	header := []any{"Transaction ID", "Date", "Month", "Account", "Description", "Merchant", "Amount EUR", "Fee EUR",
		"Type", "Category", "Spending class", "Source references", "Review status", "Notes", "Balance EUR", "Include provisional totals", "Receipt group ID"}
	ledger := [][]any{header}
	wealth := [][]any{{"Date", "SUPERSAVER", "BOI Goalsaver", "BOI Current Account", "Revolut", "Monzo", "Cash Totals",
		"Pension Mercer Workday", "Pension Efx New Ireland", "Pension SIE Zurich", "Pension Totals", "Dejiro", "Mortgage (Owed)", "Apartment Value"}}
	for i := 0; i < 6; i++ {
		day := first.AddDate(0, i-5, 0)
		groceries := [6]string{"-468.20", "-512.40", "-436.85", "-494.60", "-458.30", "-476.45"}[i]
		electricity := [6]string{"-142.80", "-168.50", "-156.90", "-121.40", "-182.60", "-149.20"}[i]
		dining := [6]string{"-187.50", "-246.80", "-165.25", "-228.75", "-192.35", "-204.85"}[i]
		refund := [6]string{"20.00", "0.00", "45.00", "0.00", "15.00", "35.00"}[i]
		salary := "4000.00"
		if i == 3 {
			salary = "4250.00"
		}
		entries := [][6]string{
			{"Salary", "Example Employer", salary, "Income", "Salary", "BOI"},
			{"Mortgage payment", "Example Mortgage", "-1200.00", "Expense", "Housing", "BOI"},
			{"Grocery shopping", "Example Market", groceries, "Expense", "Groceries", "REVOLUT"},
			{"Electricity", "Example Energy", electricity, "Expense", "Utilities", "BOI"},
			{"Dining out", "Example Cafe", dining, "Expense", "Dining", "MONZO"},
			{"Returned item", "Example Shop", refund, "Refund", "Shopping", "REVOLUT"},
			{"Household and transport", "Example Services", "-650.00", "Expense", "Living costs", "BOI"},
			{"Move to savings", "Own savings", "-300.00", "Transfer", "Savings", "BOI"},
			{"Savings received", "Own current account", "300.00", "Transfer", "Savings", "MONZO"},
		}
		extras := map[int][6]string{
			1: {"Summer holiday", "Example Travel", "-1900.00", "Expense", "Travel", "REVOLUT"},
			2: {"Car service and tyres", "Example Garage", "-990.00", "Expense", "Transport", "BOI"},
			3: {"Performance bonus", "Example Employer", "750.00", "Income", "Bonus", "BOI"},
			4: {"Appliance replacement", "Example Appliances", "-2100.00", "Expense", "Home", "BOI"},
		}
		if extra, ok := extras[i]; ok {
			entries = append(entries, extra)
		}
		number := 0
		for _, entry := range entries {
			if entry[2] == "0.00" {
				continue
			}
			ledger = append(ledger, []any{fmt.Sprintf("DEMO-%s-%d", day.Format("200601"), number), day.Format(dateLayout),
				day.Format(monthLayout), entry[5], entry[0], entry[1], entry[2], "0", entry[3], entry[4], "Demo",
				"synthetic fixture", "Imported", "Invented local demo data", "", "YES", ""})
			number++
		}
		wealth = append(wealth, []any{day.Format(dateLayout), 10000, 5000, 3000 + i*200, 500, 500,
			19000 + i*200, 50000, 20000, 10000, 80000, 12000, 180000, 300000})
	}
	return ledger, wealth
}

func (s *server) seedDemo(ctx context.Context) error {
	hash, err := passwordHash(demoPassword)
	if err != nil {
		return err
	}
	id := identity{demoEmail, newID()}
	err = s.db.run(ctx, func(tx *transaction) error {
		tx.set(id.path(), object{
			"email": id.email, "account_id": id.id, "password_hash": hash, "ai_provider": "openai", "ai_model": providerDefault("openai"),
			"workspace_preferences": object{"nutrition": true, "finance": false, "habits": false},
		})
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := s.saveFinanceConnection(ctx, id, "access_token", demoWorkbook, "synthetic-placeholder", "demo"); err != nil {
		return err
	}
	_, err = s.syncLedger(ctx, id)
	return err
}

func demoBlocks(r *http.Request) bool {
	if r.Method == http.MethodOptions {
		return false
	}
	path := r.URL.Path
	if path == "/api/finance/chat" || path == "/api/nutrition/analyze" || path == "/api/nutrition/conversation" ||
		strings.HasPrefix(path, "/api/internal/push/") {
		return true
	}
	return r.Method != http.MethodGet && r.Method != http.MethodHead && (path == "/api/finance/connection" ||
		strings.HasPrefix(path, "/api/user/ai-credentials") || path == "/api/user/openai-key" || path == "/api/user/push-subscriptions")
}

func runDemoStack(ctx context.Context, args []string) error {
	flags := cliFlags.NewFlagSet("demo-stack", cliFlags.ContinueOnError)
	minerva := flags.String("minerva", filepath.Join("..", "minerva"), "path to the Minerva checkout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if demoInProduction() {
		return errors.New("the local demo is limited to development")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return errors.New("install Node before starting the Minerva demo")
	}
	const vite = "node_modules/vite/bin/vite.js"
	if _, err := os.Stat(filepath.Join(*minerva, vite)); err != nil {
		return fmt.Errorf("Minerva requires %s", vite)
	}
	for _, address := range []string{"127.0.0.1:5000", "127.0.0.1:5173"} {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return fmt.Errorf("demo port is unavailable at %s", address)
		}
		_ = listener.Close()
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := os.MkdirAll(".local-demo", 0755); err != nil {
		return err
	}
	readyClient := &http.Client{Timeout: time.Second}
	exits := make(chan error, 2)
	var children int
	defer func() {
		cancel()
		for i := 0; i < children; i++ {
			<-exits
		}
	}()
	start := func(name string, command *exec.Cmd, address string) error {
		path := filepath.Join(".local-demo", name+".log")
		log, err := os.Create(path)
		if err != nil {
			return err
		}
		command.Stdout, command.Stderr = log, log
		if err := command.Start(); err != nil {
			_ = log.Close()
			return err
		}
		children++
		go func() {
			err := command.Wait()
			_ = log.Close()
			exits <- err
		}()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(45 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case err := <-exits:
				children--
				return fmt.Errorf("%s stopped during startup (%v). See %s", name, err, path)
			case <-ctx.Done():
				return ctx.Err()
			case <-deadline.C:
				return fmt.Errorf("%s did not become ready. See %s", name, path)
			case <-ticker.C:
				response, err := readyClient.Get(address)
				if err == nil {
					_ = response.Body.Close()
					if response.StatusCode == 200 {
						return nil
					}
				}
			}
		}
	}
	api := exec.CommandContext(ctx, self, "demo")
	api.Env = append(os.Environ(), "PORT=5000")
	if err := start("janus", api, "http://127.0.0.1:5000/health"); err != nil {
		return err
	}
	ui := exec.CommandContext(ctx, node, vite, "--host", "127.0.0.1", "--port", "5173", "--strictPort")
	ui.Dir = *minerva
	ui.Env = append(os.Environ(), "VITE_JANUS_API_URL=http://127.0.0.1:5000", "VITE_LOCAL_DEMO=true")
	if err := start("minerva", ui, "http://127.0.0.1:5173"); err != nil {
		return err
	}
	fmt.Println("Minerva at http://127.0.0.1:5173")
	fmt.Println("Janus at http://127.0.0.1:5000")
	fmt.Printf("Use the demo account %s / %s. Press Ctrl+C to stop both services.\n", demoEmail, demoPassword)
	select {
	case <-ctx.Done():
		return nil
	case err := <-exits:
		children--
		return fmt.Errorf("a demo service stopped (%v). See .local-demo", err)
	}
}
