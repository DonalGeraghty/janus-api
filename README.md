# Janus API

**The shared backend for personal applications and external AI integrations.**

Janus is a Python/Flask REST API that owns authentication, account data, business rules and integration boundaries for Nyx and Praxis.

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

Python 3.11 (CI version). Create and activate a virtual environment:

```bash
pip install -r requirements.txt
python -m unittest discover -s tests -v
```

For a credential-free synthetic demo:

```bash
python run_demo.py
```

In a sibling Nyx checkout, run `npm ci` and `npm run dev:demo`, then open the local demo sign-in. Demo data resets on restart and external AI/Sheets connections are disabled.

For normal development, configure [`.env.example`](.env.example) securely and use Application Default Credentials when accessing Google Cloud:

```bash
python app.py
```

Local API defaults to port 5000; the production container serves port 8080 with `/health`.

## API boundaries

Normal account endpoints use the Janus session JWT. Praxis instead uses a dedicated, revocable nutrition-only bearer token, managed in Nyx Account through `/api/user/external-llm-nutrition-token`. It cannot authenticate normal Janus routes.

| Method | Endpoint |
| --- | --- |
| GET | `/api/v1/external-llm/nutrition/today` |
| GET | `/api/v1/external-llm/nutrition/daily?date=YYYY-MM-DD` |
| GET | `/api/v1/external-llm/nutrition/history?start=YYYY-MM-DD&end=YYYY-MM-DD` |

History is inclusive and capped at 31 days; dates use Europe/Dublin. Empty days indicate no records. No AI provider is called on these reads. Responses are not cached and raw source messages are omitted. The OAuth boundary for ChatGPT is owned by Praxis, not Janus.

## Code map

- `routes/` — HTTP endpoints and request handling.
- `core/` — validation, business rules and calculations.
- `services/` — persistence, integrations and AI providers.
- `scripts/` — administrator and provisioning utilities.
- `tests/` — API, accounting, security and lifecycle checks.

Finance-specific code is organized under the corresponding finance directories. Use source and tests as the implementation reference.

## Deployment

[GitHub Actions](.github/workflows/deploy.yml) validates imports, runs Python tests, builds a Docker image before Google authentication, uses Workload Identity Federation, pushes to Artifact Registry and deploys to Cloud Run from main. It checks the deployed health endpoint.

Actions variables: `GCP_WORKLOAD_IDENTITY_PROVIDER`, `GCP_SERVICE_ACCOUNT`.

Application configuration includes `JWT_SECRET_KEY`, `VAPID_PRIVATE_KEY`, `VAPID_PUBLIC_KEY`, `VAPID_SUBJECT` and `PUSH_CRON_SECRET` as required by the workflow. Never publish actual values. Runtime IAM, APIs, KMS and the reminder scheduler are provisioned separately, not by the deployment workflow.

Janus uses its dedicated runtime identity, scoped KMS access and keyless impersonation of the Sheets reader. The finance workbook must be shared Viewer and approved using the administrator scripts `scripts/setup_sheets_reader.py` and `scripts/approve_finance_workbook.py`. The legacy-named KMS keyring is retained for existing encrypted credentials; retiring a similarly named service account does not retire that keyring.

Shared architecture and detailed operational documentation belong in [Atlas Docs](https://github.com/DonalGeraghty/atlas-docs).

### Workspace preferences

Account profile responses (`register`, `login`, `me`) include `workspace_preferences` for `nutrition`, `finance` and `habits`. New accounts are created with Nutrition enabled and Finance and Habits disabled; users can enable them in Nyx Account → Workspaces. Missing settings on existing accounts still default to enabled. `PUT /api/user/workspaces/<workspace>` with `{"enabled": false}` updates one setting on the authenticated account and returns the complete map. These are display preferences only; data and API access are unchanged.
