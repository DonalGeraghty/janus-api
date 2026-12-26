# Janus API

**The shared backend for personal applications and external AI integrations.**

Janus is a Go REST API that owns authentication, account data, business rules and integration boundaries for Nyx and Praxis.

[Atlas documentation](https://github.com/DonalGeraghty/atlas-docs) · [Nyx UI](https://github.com/DonalGeraghty/nyx-ui) · [Praxis MCP](https://github.com/DonalGeraghty/praxis-mcp)

## Responsibilities

| Area | Responsibility |
| --- | --- |
| Accounts | Authentication, account settings, data export and guarded deletion |
| Nutrition | AI-assisted meal analysis, validated entries and totals |
| Habits | Schedules, check-ins, streaks and reminders |
| Finance | Read-only Sheets imports, deterministic ledger aggregation, reports and scoped AI questions |
| AI | OpenAI, Anthropic and Mistral adapters; encrypted per-user provider credentials |
| External integrations | Scoped, read-only nutrition API for Praxis |

Firestore stores account-owned application records. Habit state uses `users/{email}/habits/state` after the collection rename in [PR #52](https://github.com/DonalGeraghty/janus-api/pull/52); dated check-ins remain in `users/{email}/habit_checkins`. Cloud KMS protects provider credentials. Google Sheets remains the authoritative finance workbook; Janus does not write to it. Finance uses an approved account/workbook binding, a dedicated impersonated reader and in-memory snapshots. A restart can require a new sync; missing coverage is not zero spending.

## Finance accounting contract

The combined data ledger is the source of truth for transaction ID, month, signed EUR amount, type, category and inclusion flag. Entry assistants (including Dot) and statement reconciliation apply categorisation and accounting policy before writing the ledger; Janus does not reclassify entries or apply Firestore rules during sync, reports, finance chat or ledger export.

- Sum included (`YES`) Income, Expense and Refund rows by calendar month and recorded category. Expenses are negative; refunds are positive and offset the same category.
- Transfers are never budget expenditure. Sinking-fund contributions are recorded as included expenses, receiving legs and previously funded payments excluded; separately record any unfunded portion and refunds of unused recognised contributions.
- Never infer balances, change categories, or reconstruct accounting from descriptions. Net worth uses the separate dated snapshot tab.
- Flag malformed or duplicate IDs for review without modifying the sheet; preserve month-only entries as provisional. Historical rules and dry-run/export endpoints remain for compatibility, not calculation. Report metadata's legacy rule-set version is fixed at zero.

See [Atlas finance integration](https://github.com/DonalGeraghty/atlas-docs/blob/main/integrations/finance.md).

## Development

Install Go 1.26.5 or later.

```bash
go test ./...
go vet ./...
```

Start the credential-free synthetic demo with:

```bash
go run ./cmd/janus demo
```

In a sibling Nyx checkout, run `npm ci` and `npm run dev:demo`, then open the local demo sign-in. Demo data resets on restart and external AI/Sheets connections are disabled.

Use `go run ./cmd/janus demo-stack --minerva ../minerva` to launch Janus and a Minerva checkout that already has its Node dependencies installed.

For normal development, configure [`.env.example`](.env.example) and use Application Default Credentials to access Google Cloud.

```bash
go run ./cmd/janus
```

Local API defaults to port 5000; the production container serves port 8080 with `/health`.

Set `JANUS_STORAGE=memory` to run locally without cloud persistence. With a local Firestore emulator running, set `FIRESTORE_EMULATOR_HOST` before `go test ./...` to include the Firestore compatibility tests.

## API boundaries

Normal account endpoints use the Janus session JWT. Praxis instead uses a dedicated, revocable nutrition-only bearer token, managed in Nyx Account through `/api/user/external-llm-nutrition-token`. It cannot authenticate normal Janus routes.

| Method | Endpoint |
| --- | --- |
| GET | `/api/v1/external-llm/nutrition/today` |
| GET | `/api/v1/external-llm/nutrition/daily?date=YYYY-MM-DD` |
| GET | `/api/v1/external-llm/nutrition/history?start=YYYY-MM-DD&end=YYYY-MM-DD` |

History is inclusive and capped at 31 days; dates use Europe/Dublin. Empty days indicate no records. No AI provider is called on these reads. Responses are not cached and raw source messages are omitted. The OAuth boundary for ChatGPT is owned by Praxis, not Janus.

## Code map

- `cmd/janus/main.go` is the canonical CLI entry point. The small root `main.go` preserves compatibility with existing `go run .` and `go build .` callers.
- `internal/app/` assembles the HTTP server, account access, transactional storage, provider integrations, feature handlers and CLI commands. Handlers remain together while they share the server's private state.
- `internal/auth/` owns password hashing and legacy password verification.
- `internal/finance/` owns deterministic authoritative-ledger classification and totals, independent of HTTP and Firestore.
- `internal/app/assets/` keeps embedded API contracts and catalogues alongside the application; `internal/app/testdata/` holds migration fixtures.
- Unit tests live beside their packages. `internal/app/server_test.go` covers the API, migration compatibility and account lifecycle.

All packages are delivered as one Janus binary. Keep new domain logic independent of HTTP and storage where practical, and extract further packages as their dependencies become explicit.

## Deployment

[GitHub Actions](.github/workflows/ci.yml) runs Go formatting, vet, race and Firestore emulator checks and builds the container for branch pushes and pull requests defined in the workflow. The [deployment workflow](.github/workflows/deploy.yml) waits for those checks on main before authenticating with Workload Identity Federation, pushing to Artifact Registry, deploying to Cloud Run, and checking `/health`.

Actions variables: `GCP_WORKLOAD_IDENTITY_PROVIDER`, `GCP_SERVICE_ACCOUNT`.

Production requires a nonempty `JWT_SECRET_KEY`. The deployment workflow uses the GitHub Actions secret when provided, otherwise retains the existing Cloud Run value or Secret Manager reference. For an existing service without a signing key, it provisions a random 256-bit key once in Cloud Run; existing sessions signed with the old development fallback must sign in again. For a first deployment to a new service, configure the Actions secret before running the workflow. Prefer a managed secret for long-term credential storage. The optional `VAPID_PRIVATE_KEY`, `VAPID_PUBLIC_KEY`, `VAPID_SUBJECT` and `PUSH_CRON_SECRET` Actions secrets update existing settings only when nonempty. Never publish actual values. Runtime IAM, APIs, KMS and the reminder scheduler are provisioned separately, not by the deployment workflow.

Janus uses its dedicated runtime identity, scoped KMS access, and keyless impersonation of the Sheets reader. Set up the reader with `go run ./cmd/janus setup-sheets-reader --project PROJECT_ID`, share the workbook as Viewer, then approve it with `go run ./cmd/janus approve-workbook --project PROJECT_ID`. Generate VAPID values and a scheduler secret with `go run ./cmd/janus generate-vapid-keys`. Existing password hashes, JWT claims, Firestore paths, and KMS credential versions are supported by the Go runtime.

Shared architecture and detailed operational documentation belong in [Atlas Docs](https://github.com/DonalGeraghty/atlas-docs).

### Workspace preferences

Account profile responses (`register`, `login`, `me`) include `workspace_preferences` for `nutrition`, `finance` and `habits`. New accounts are created with Nutrition enabled and Finance and Habits disabled; users can enable them in Nyx Account → Workspaces. Missing settings on existing accounts still default to enabled. `PUT /api/user/workspaces/<workspace>` with `{"enabled": false}` updates one setting on the authenticated account and returns the complete map. These are display preferences only; data and API access are unchanged.

### Temporary meal photos

The authenticated nutrition analysis and conversation endpoints accept an optional
`attachments` array of up to three `{"type":"image","mime_type":"image/jpeg","data":"<base64>"}`
objects (JPEG or PNG on the wire, 2 MiB and 2048 pixels per side, 9 MiB total
request). Images are validated and normalized to JPEG in memory before forwarding
with the selected vision-capable model. The AI settings model catalogue exposes
`capabilities.vision`; unverified custom models cannot receive images. Text-only
requests and structured meal responses remain unchanged. An image-only request
uses a default meal-analysis prompt.

Janus does not persist attachments, echo them, or add them to conversation history.
Only the reviewed meal can be saved through the existing entries endpoint. Provider
data retention policies still apply; OpenAI requests retain `store: false`.
