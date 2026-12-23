package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	cliFlags "flag"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	webpush "github.com/SherClockHolmes/webpush-go"
)

func generateVAPIDKeys() error {
	private, public, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return err
	}
	var cron [32]byte
	if _, err := rand.Read(cron[:]); err != nil {
		return err
	}
	fmt.Printf("VAPID_PRIVATE_KEY=%s\nVAPID_PUBLIC_KEY=%s\nPUSH_CRON_SECRET=%s\n", private, public,
		base64.RawURLEncoding.EncodeToString(cron[:]))
	return nil
}

func approveWorkbook(ctx context.Context, args []string) error {
	flags := cliFlags.NewFlagSet("approve-workbook", cliFlags.ContinueOnError)
	project := flags.String("project", "", "Google Cloud project ID")
	email := flags.String("email", "", "existing Janus login email")
	workbook := flags.String("workbook", "", "private Google Sheets link or ID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *project == "" {
		return errors.New("--project is required")
	}
	input := bufio.NewReader(os.Stdin)
	if *email == "" {
		fmt.Print("Janus login email: ")
		*email, _ = input.ReadString('\n')
	}
	if *workbook == "" {
		fmt.Print("Private spreadsheet link or ID: ")
		*workbook, _ = input.ReadString('\n')
	}
	address := normalizeEmail(*email)
	if !validEmail(address) {
		return errors.New("supply the existing Janus login email")
	}
	target, err := normalizeWorkbook(*workbook)
	if err != nil {
		return err
	}
	client, err := firestore.NewClient(ctx, *project)
	if err != nil {
		return err
	}
	defer client.Close()
	db := &database{firestore: client}
	path := "users/" + address
	err = db.run(ctx, func(tx *transaction) error {
		user, err := tx.get(path)
		if err != nil {
			return err
		}
		generation := str(user["account_id"])
		if generation == "" || flag(user["account_deletion_in_progress"]) {
			return errors.New("the Janus account is unavailable or being deleted")
		}
		settings, err := tx.get(path + financeSettingsPath)
		if err != nil {
			return err
		}
		if settings == nil {
			settings = object{}
		}
		settings[financeApproval] = object{"account_id": generation, "workbook_id": target, "approved_at": iso(time.Now().UTC())}
		tx.set(path+financeSettingsPath, settings)
		return nil
	})
	if err == nil {
		fmt.Println("Workbook approved for the existing Janus account generation.")
	}
	return err
}

func setupSheetsReader(ctx context.Context, args []string) error {
	flags := cliFlags.NewFlagSet("setup-sheets-reader", cliFlags.ContinueOnError)
	project := flags.String("project", "", "Google Cloud project ID")
	region := flags.String("region", "europe-west1", "Cloud Run region")
	service := flags.String("service", "janus-api", "Cloud Run service name")
	name := flags.String("reader-name", "minerva-sheets-reader", "Sheets reader service account name")
	developer := flags.String("developer-email", "", "optional local reader impersonator")
	if err := flags.Parse(args); err != nil {
		return err
	}
	reader := *name + "@" + *project + ".iam.gserviceaccount.com"
	if !readerPattern.MatchString(reader) {
		return errors.New("supply a valid Google Cloud project ID and reader service account name")
	}
	gcloud, err := exec.LookPath("gcloud")
	if err != nil {
		return errors.New("install the Google Cloud CLI and sign in first")
	}
	run := func(arguments ...string) (string, error) {
		command := exec.CommandContext(ctx, gcloud, append(arguments, "--project="+*project, "--quiet")...)
		output, err := command.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("Google Cloud setup failed: %s", strings.TrimSpace(string(output)))
		}
		return strings.TrimSpace(string(output)), nil
	}
	runtime, err := run("run", "services", "describe", *service, "--region="+*region, "--format=value(spec.template.spec.serviceAccountName)")
	if err != nil {
		return err
	}
	if !strings.HasSuffix(runtime, ".gserviceaccount.com") {
		return errors.New("could not determine the Janus runtime service account")
	}
	if _, err := run("services", "enable", "iam.googleapis.com", "iamcredentials.googleapis.com", "sheets.googleapis.com"); err != nil {
		return err
	}
	existing, err := run("iam", "service-accounts", "list", "--filter=email:"+reader, "--format=value(email)")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(existing), reader) {
		if _, err := run("iam", "service-accounts", "create", *name, "--display-name=Minerva Sheets reader",
			"--description=Reads explicitly shared finance workbooks"); err != nil {
			return err
		}
	}
	members := []string{"serviceAccount:" + runtime}
	if *developer != "" {
		members = append(members, "user:"+*developer)
	}
	for _, member := range members {
		if _, err := run("iam", "service-accounts", "add-iam-policy-binding", reader, "--member="+member,
			"--role=roles/iam.serviceAccountTokenCreator", "--condition=None"); err != nil {
			return err
		}
	}
	fmt.Printf("Sheets reader configured at %s. Share the workbook with this address as Viewer.\n", reader)
	fmt.Printf("FINANCE_SHEETS_SERVICE_ACCOUNT=%s\n", reader)
	return nil
}
