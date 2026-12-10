# Janus API

Janus API powers Habits, Nutrition, and Finance in the unified [Nyx](https://github.com/DonalGeraghty/nyx) frontend. It provides authentication, encrypted per-user AI credentials, habit tracking, meal analysis, finance rules, read-only Google Sheets access, and account-owned storage. The standalone Aether and Minerva frontends use the same API during the rollout.

The existing production API supports unified Nyx. The frontend rollout uses the same account IDs, provider settings, saved records, and approved workbook connections. Users moving from a different frontend origin may need to sign in again because browsers keep each origin's session separately.

Read-only ledger sync: `POST /api/finance/sync` reads the account's workbook (`combined data` A:Q) with an automatically refreshed service-account token (or an existing legacy token), mapping columns by header name. Sheets native values are parsed explicitly (1900-system serial dates, native numerics); money is handled as `Decimal` and serialized as decimal strings with `currency: EUR`, timezone `Europe/Dublin`; unknown values stay null, never zero. Snapshots are derived, in-memory and per-account: one sync lock per account, atomic swap on success, and a failed or rejected sync retains the last good snapshot with `stale: true` (a 401/403 from Google maps to 409 `sheets_reconnect_required`). After a restart the status endpoint reports `sync_required` rather than empty data. The snapshot cache is never shared across instances or treated as durable; a private Cloud Storage snapshot is the follow-up if multi-instance stability is required. Janus never writes to the workbook.

Read API: every endpoint reads one pinned snapshot (meta carries `snapshot_id` + `rule_set_version`; no mixed versions) and requires a prior successful sync (`409 sync_required` otherwise). Periods are whole calendar months in Europe/Dublin (`this_month` default, `last_month`, `last_3/6/12` including current, `ytd`, `all`, or custom `start`/`end`); missing months are reported as gaps, never zeros. Cash-flow calculations sum signed Amount EUR for Income/Expense/Refund with inclusion YES, apply active rules deterministically (priority desc, rule_id asc; first match per independent effect wins) with per-row reasons, exclude transfers/savings/Food Pot from cash flow, report investment principal separately, never subtract Fee EUR twice, count receipt groups once, and enforce duplicate/failed/reverted exclusions in code regardless of rules. The sinking fund keeps a stateful recognised-balance ledger across all history; unknown opening recognition blocks unsupported exclusions and is flagged provisional. Money is Decimal, serialized as decimal strings in EUR.

Finance agent: `POST /api/finance/chat` requires a synced snapshot and the account's selected, KMS-stored AI credential. The agent starts with a small overview, then chooses native OpenAI/Anthropic/Mistral tools for exact scoped totals, spending breakdowns, monthly cashflow, period comparisons, small transaction pages and financial status. Janus validates every argument, scopes every read to the authenticated account and performs all arithmetic. Results label periods, filters, refunds, missing months and pagination. Responses carry the sources checked, snapshot/current-rule metadata, coverage, stale flag and a privacy note; they are `no-store` and financial payloads are never logged. Every provider round and final answer rechecks that the pinned evidence has not changed.

## Retired planning endpoints

| Retired feature | Former requests | HTTP response |
| --- | --- | --- |
| Budget planner | `GET /api/finance/budget/context`, `POST /api/finance/budget/plan`, `GET /api/finance/budgets` | `404 Not Found` |
| Habit Assistant drafting | `POST /api/habits/draft` | `405 Method Not Allowed` |
| Meal recommendations | `POST /api/nutrition/recommend` | `404 Not Found` |

Habit tracking, meal analysis, nutrition logging, finance reporting, and finance Ask continue through their existing endpoints.

## Retired flashcard functionality

Minerva now uses its finance dashboard and Account pages. The former flashcard CRUD/due/review endpoints, `POST /api/minerva/respond`, and `GET/PUT /api/user/minerva-settings` are removed and return 404. Card drafting prompts, provider methods, scheduling, and operational card storage code are removed too.

Existing stored flashcards and review history are not migrated or erased by this release. Shared legacy-account cleanup removes historical collections and retired integration credentials during explicit account deletion, with account-generation and deletion-token checks. Habit, nutrition and finance routes, shared authentication, and AI credential/model settings remain active.

## Finance rules

Finance access requires an account-owned connection. New connections use a dedicated Sheets service account and an administrator-approved workbook binding for the exact Janus account generation. The shared reader's Google access does not authorize other Janus users to connect to a workbook. Existing KMS-encrypted token connections keep working until a successful migration replaces their token document with metadata only. Google Sheets remains authoritative; Janus only reads it. All finance responses are `Cache-Control: no-store`.

### Keyless Google Sheets setup

Run once as a Google Cloud administrator from the repository root:

```powershell
python scripts/setup_sheets_reader.py --project YOUR_PROJECT --developer-email YOUR_GOOGLE_LOGIN
```

This discovers Janus's current Cloud Run runtime identity, creates `minerva-sheets-reader` if needed, enables the Sheets/IAM Credentials APIs, and grants Token Creator to the runtime and optional developer **on the reader account only**. It creates no key files and performs no deployment. The reader needs no project-wide data role. Share the specific spreadsheet with its email as **Viewer**.

Approve the private workbook for an existing Janus account. The command prompts for the Janus login email and spreadsheet link; neither belongs in source control:

```powershell
gcloud auth application-default login
gcloud auth application-default set-quota-project YOUR_PROJECT
python scripts/approve_finance_workbook.py --project YOUR_PROJECT
```

Approval stores the current account ID and workbook ID under the account's `finance_settings/settings` document. Clients cannot create approvals. Recreating an account requires fresh approval. To switch workbooks, approve the replacement first. Disconnect retains approval and rules; revoking Google access separately requires removing the reader from the Sheet's sharing settings.

Configure `FINANCE_SHEETS_SERVICE_ACCOUNT=minerva-sheets-reader@YOUR_PROJECT.iam.gserviceaccount.com`. Cloud Run's attached identity impersonates the reader. Locally, `gcloud auth application-default login` supplies the developer identity; it needs Token Creator on the reader. Python's google-auth requests only the `spreadsheets.readonly` target scope and refreshes credentials on demand. The deployment workflow configures the reader email for its project. Provision the reader before deploying this change. Synthetic demo mode still needs no cloud credentials.

Account displays the reader email with a Copy button and accepts a spreadsheet link or ID. Connecting checks approval **before** calling Google, verifies the combined-data header, then replaces the connection. Failed verification preserves the existing connection. The frontend starts a full import after connecting and confirms completion separately.

Snapshots and sync statuses are bound to the account generation, workbook, connection ID and reader identity. Replacing/disconnecting invalidates derived data; an in-flight import rechecks its binding before publication, and every read verifies its snapshot still belongs to the current connection. Removed approvals deny service-account access. Historical accounting and receipt-allocation changes remain separate follow-ups.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/finance/connection` | Safe connection metadata and service-account setup/approval status |
| `PUT` | `/api/finance/connection` | Verify `{ "mode": "service_account", "workbook_id": "Sheet link or ID" }`; legacy token requests remain supported |
| `DELETE` | `/api/finance/connection` | Disconnect and clear imported data; saved rules and approval are retained |
| `POST` | `/api/finance/sync` | Pull `combined data` A:Q via Sheets API (UNFORMATTED_VALUE), validate, atomically publish an in-memory snapshot; failed sync keeps last good data with `stale` |
| `GET` | `/api/finance/sync/status` | Last success/attempt, snapshot ID, rule-set version, stale flag, coverage (months, cutoff) and `sync_required` after restart |
| `GET` | `/api/finance/transactions` | Filtered, paginated, bounded rows with per-row rule reason; `period` preset or `start`/`end` whole months |
| `GET` | `/api/finance/summary` | Income/spending/refunds/net, separate transfers and investment, sheet-vs-rule-adjusted reconciliation bridge, gaps, provisional flag |
| `GET` | `/api/finance/cashflow?by=month\|category\|breakdown` | Signed monthly net movements, category totals, or per-month income/expense/refund category breakdowns for in-chart drilldown |
| `GET` | `/api/finance/categories`, `/merchants`, `/trends` | Server-side aggregates over a period |
| `GET` | `/api/finance/net-worth` | Dated snapshot-tab balances; subtotals never double counted; explicit unavailable state when the tab is missing/unrecognized |
| `GET` | `/api/finance/sinking-funds` | Stateful recognised-balance ledger; provisional until the opening balance is verified |
| `POST` | `/api/finance/chat` | `{message, history?}` read-only finance agent with scoped native tool calls; exact server-computed totals and source metadata; no write tools; prompt/answer not persisted |
| `GET` | `/api/finance/rules?include_deleted=&scope=&status=` | List rules and the current `rule_set_version` |
| `POST` | `/api/finance/rules` | Create one validated rule (201) |
| `DELETE` | `/api/finance/rules?rule_set_version=` | Soft delete every current rule in one transaction. Requires the current version and returns 409 if the rule set has changed. The previous version can be restored from History. |
| `PUT` | `/api/finance/rules/{rule_id}` | Version-checked update (`revision` required; 409 on mismatch) |
| `DELETE` | `/api/finance/rules/{rule_id}?revision=` | Soft delete (kept in history, hidden from default listing) |
| `POST` | `/api/finance/rules/import` | `{ "csv": "...", "mode": "preview" \| "commit" }`; preview validates and lists create/update/unchanged, held and conflicting rows; commit applies atomically in one transaction and bumps the rule-set version once. Missing rows are never implicitly replaced |
| `GET` | `/api/finance/rules/export?format=csv\|json` | CSV download (formula-injection escaped) or lossless JSON |
| `POST` | `/api/finance/rules/test` | Dry-run active rules against up to 100 sample rows; no mutations |
| `GET` | `/api/finance/rules/history` | Rule-set versions with actor, summary and changed IDs |
| `POST` | `/api/finance/rules/restore/{version}` | Restore a previous rule-set version |

Rules are data, never code. Fields, operators and actions are validated against fixed allowlists (`core/finance/rule_engine.py`); an unknown action can never activate and is held with status `review`. Conflicting active assignments (same condition and priority, different outcomes) are reported and the incoming rows are held for review. Priority order is deterministic: higher `priority` first, then `rule_id`. CSV columns are `rule_id,scope,name,type,field,operator,value,action,action_value,priority,status,source_section,description`; `scope` is `janus` (executable/reporting) or `chatgpt_workflow` (reference only). Request bodies are capped at 256 KiB.

Row rules have three independent effects: an accounting decision (`classify`, `exclude`, `allocate`, `reverse`), a category override (`set_category`), and a review flag (`flag`). The first matching rule for each effect wins, so a high-priority classification does not hide a category or review rule. Predicates use the original row plus inferred event fields; actions do not trigger other predicates. `classify` accepts Income, Expense, Refund or Transfer, optionally `Type:Category`; an explicit `set_category` overrides that fallback category. Conflicts are checked within each effect, so compatible classification and category rules can be imported together.

`allocate:unfunded_portion_only` and `reverse:previously_recognised_expense` use the shared sinking fund calculation. Structured contributions build verified balances for management fees, local property tax, or a shared pool. Structured bills consume verified funds for their own purpose and then the shared pool, leaving only the unfunded expense. Structured releases return verified funds as refunds. Receiving legs and migrations between owned accounts leave the budget and recognised balance unchanged.

The Sheet's existing sinking fund expenses and refunds retain their amounts and categories, including Tax. Inferred transfers stay outside the budget, and notes alone cannot establish funds available for later automatic allocations. An inferred or source-excluded bill makes the remaining recognition for its purpose and the shared pool uncertain. The displayed recognised balance is provisional because the Sheet has no verified opening balance or structured allocation links.

Wrong-context rule actions receive `rule_context_not_supported`. `applied_rules` records the actions that affected the row. A dry run may still show a matching candidate under `outcome` for a predicate-only sample without ledger fields. Workflow rules and reference actions such as `allow:sinking_fund`, `include:cash_assets`, and `require_evidence` do not execute. Existing reporting flags can mark a row for review. Sheet-excluded, invalid, duplicate, failed and reverted transactions stay outside adjusted budget totals.

Ledger rows expose `derived.applied_rules`, the primary accounting outcome, warnings, and the effective amount. The dry-run endpoint returns the same `derived` interpretation and uses the same accounting engine, alongside all predicate matches. Stateful dry runs need the relevant preceding contributions in the supplied rows; a partial sample cannot establish a historical recognised balance. Invalid JSON action values are rejected; CSV action values that cannot execute are held for review.

Storage lives under `users/{email}` in Firestore: `finance_rules/{rule_id}`, `finance_rule_history/{version}` (full snapshot per version) and `finance_settings/settings` (holds `rule_set_version`). Every mutation is one transaction that reads first, guards the account generation and deletion tombstone, and writes rules, settings and history together. The local in-memory fallback follows the same rules, and guarded account deletion removes all three collections without touching the external Sheet. Run the finance tests with `python -m unittest discover -s tests -p test_finance_rules_api.py`.

## Responsibilities

- Register users and issue seven-day JWT access tokens
- Store password hashes rather than plaintext passwords
- Verify user-supplied OpenAI, Mistral AI, and Anthropic API keys
- Encrypt provider keys with Google Cloud KMS before persistence
- Persist each user's selected provider and model
- Analyze meal descriptions with structured responses from the selected model (Nyx)
- Create, list, update, and delete user-owned nutrition entries (Nyx)
- Manage habits, categories, groups, schedules, timezone settings, dated check-ins, and streak statistics
- Store opt-in Web Push settings/subscriptions and dispatch local-time reminders
- Delete credentials, nutrition data, workout history, and flashcards when an account is removed
- Delete habit definitions and check-ins as part of guarded account deletion
- Expose health and database-status endpoints for deployment checks

## Architecture

```text
Nyx (React/Vite frontend)
  └─ Janus API (Flask)
       ├─ Firestore
       │    ├─ users/{email}                          (shared account settings)
       │    ├─ users/{email}/nutrition_entries/{entry}
       │    ├─ users/{email}/aether/state
       │    ├─ users/{email}/habit_checkins/{habit_id}_{date}
       │    ├─ users/{email}/workout_history/{entry}       (legacy cleanup only)
       │    ├─ users/{email}/flashcards/{card}           (legacy cleanup only)
       │    ├─ users/{email}/flashcard_reviews/{review} (legacy cleanup only)
       │    ├─ users/{email}/private/openai
       │    ├─ users/{email}/private/mistral
       │    └─ users/{email}/private/anthropic
       ├─ Google Cloud KMS
       │    └─ encrypts and decrypts each provider key
       ├─ OpenAI Responses API
       ├─ Mistral AI Chat API
       └─ Anthropic Messages API
```

See [Overall architecture](#overall-architecture) for the frontend rollout and Google Cloud deployment.

## Tech stack

- Python 3.11
- Flask and Flask-CORS
- Pydantic
- PyJWT
- Firebase Admin and Google Cloud Firestore
- Google Cloud KMS
- OpenAI, Mistral AI, and Anthropic Python SDKs
- pywebpush/py-vapid for standards-based Web Push

## Local development

### Run the unified Nyx demo

Install the Janus Python dependencies and run `npm ci` in the Nyx checkout.
Start Janus in one terminal and Nyx in another:

```powershell
# In janus-api
python run_demo.py

# In nyx
npm run dev:demo
```

Open [Nyx on port 5173](http://127.0.0.1:5173) and select **Open local Janus demo**.
Janus runs on loopback port 5000. Stop each process with Ctrl+C.

The dedicated `run_demo.py` development harness substitutes in-memory storage
and synthetic Sheets responses, while using the normal password/JWT login,
habit and nutrition routes, ledger parser, sync, accounting, and finance rules.
It supplies six months of invented transactions and horizontal wealth snapshots
relative to today's Europe/Dublin date. Data and edits reset on restart, and
tokens expire on restart.
Responses identify the source as `local_demo`. No Firestore, Sheets, KMS or AI
credentials are needed or used. AI requests and external connection changes are
disabled. Sinking recognition remains provisional.
Production still uses `app:app`; the demo is bound to loopback only.

For the standalone Minerva demo, run `python start_local_demo.py` with a sibling Minerva checkout or pass `--minerva` with its path.

### Requirements

- Python 3.11 or newer
- A Firestore-enabled Google Cloud project for persistent data
- A symmetric Cloud KMS key for AI credential storage
- Google Application Default Credentials or a service-account credential

Create a virtual environment and install the dependencies:

```bash
python -m venv .venv
python -m pip install -r requirements.txt
```

Activate the environment before running commands:

```powershell
# PowerShell
.\.venv\Scripts\Activate.ps1
```

```bash
# macOS or Linux
source .venv/bin/activate
```

Copy [`.env.example`](.env.example) to `.env` and fill in real values:

```dotenv
FLASK_ENV=development
JWT_SECRET_KEY=replace-with-a-long-random-secret
OPENAI_MODEL=gpt-5.6-sol
MISTRAL_MODEL=mistral-small-2603
ANTHROPIC_MODEL=claude-sonnet-5
AI_KMS_KEY_NAME=projects/PROJECT_ID/locations/REGION/keyRings/janus-gate/cryptoKeys/user-openai-keys
VAPID_PRIVATE_KEY=base64url-private-key
VAPID_PUBLIC_KEY=base64url-public-key
VAPID_SUBJECT=mailto:admin@example.com
PUSH_CRON_SECRET=replace-with-a-long-random-secret

# Optional when Application Default Credentials are not available:
# GOOGLE_APPLICATION_CREDENTIALS=/absolute/path/to/service-account.json

# Optional; defaults to 5000:
# PORT=5000

# Optional; otherwise JWT_SECRET_KEY is used:
# OPENAI_SAFETY_SALT=replace-with-an-independent-random-secret
```

Start the API:

```bash
python app.py
```

The server listens on `http://localhost:5000` unless `PORT` is set.

When Firestore is unavailable, local authentication, profile settings, nutrition operations, and habit tracking fall back to process memory. That data disappears when the server restarts. AI credential storage deliberately has no plaintext or in-memory fallback: Firestore or KMS failures cause those operations to fail closed.

## Authentication

Register or log in to receive a JWT, then supply it to protected endpoints:

```http
Authorization: Bearer <token>
```

Passwords must contain at least eight characters. JWTs use HS256 and expire after seven days.

## API

| Method | Path | Authentication | Purpose |
| --- | --- | --- | --- |
| `POST` | `/api/auth/register` | No | Create an account and return a JWT |
| `POST` | `/api/auth/login` | No | Authenticate and return a JWT |
| `GET` | `/api/auth/me` | Bearer JWT | Return the current user |
| `DELETE` | `/api/auth/account` | Bearer JWT | Delete the account after password confirmation |
| `GET` | `/api/user/ai-settings` | Bearer JWT | Return the selected model, provider catalog, and safe key statuses |
| `PUT` | `/api/user/ai-settings` | Bearer JWT | Select an allowlisted provider and model |
| `PUT` | `/api/user/ai-credentials/{provider}` | Bearer JWT | Authenticate, encrypt, and store that provider's API key without generating output |
| `GET` | `/api/user/ai-credentials/{provider}` | Bearer JWT | Return safe credential-status metadata |
| `DELETE` | `/api/user/ai-credentials/{provider}` | Bearer JWT | Remove that provider's credential |
| `GET/PUT` | `/api/user/push-settings` | Bearer JWT | Read or change daily reminder settings |
| `POST/DELETE` | `/api/user/push-subscriptions` | Bearer JWT | Add or remove this device's Push subscription |
| `PUT/GET/DELETE` | `/api/user/openai-key` | Bearer JWT | Compatibility alias for the OpenAI credential |
| `POST` | `/api/nutrition/analyze` | Bearer JWT | Analyze a meal without saving it |
| `POST` | `/api/nutrition/entries` | Bearer JWT | Save a reviewed nutrition entry |
| `GET` | `/api/nutrition/entries` | Bearer JWT | List entries, optionally filtered by date |
| `PUT` | `/api/nutrition/entries/{entry_id}` | Bearer JWT | Replace an owned entry and recalculate totals |
| `DELETE` | `/api/nutrition/entries/{entry_id}` | Bearer JWT | Delete an owned entry |
| `GET` | `/api/habits` | Bearer JWT | Return habits, categories, groups, timezone, streak statistics, and today's check-ins |
| `POST` | `/api/habits` | Bearer JWT | Create a yes/no habit |
| `PUT/DELETE` | `/api/habits/{habit_id}` | Bearer JWT | Edit, reorder, archive/restore, or permanently delete a habit and its check-ins |
| `PUT` | `/api/habits/settings` | Bearer JWT | Set the account's IANA habit timezone |
| `GET` | `/api/habit-checkins` | Bearer JWT | List check-ins for an inclusive start/end date range of at most 366 days |
| `PUT` | `/api/habits/{habit_id}/checkins/{date}` | Bearer JWT | Idempotently complete or undo a dated habit |
| `POST` | `/api/habit-categories` or `/api/habit-groups` | Bearer JWT | Create a category or routine group |
| `PUT/DELETE` | `/api/habit-categories/{id}` or `/api/habit-groups/{id}` | Bearer JWT | Rename/reorder/remove a label; removing it clears its habit associations |
| `POST` | `/api/internal/push/reminders` | `X-Cron-Secret` | Dispatch due reminders from Cloud Scheduler |
| `GET` | `/health` | No | Return service and database status |
| `GET` | `/` | No | List the available endpoints |

The entries list accepts:

- `date=YYYY-MM-DD` to select one UTC calendar day
- `limit=1..100`, defaulting to `50`
- `start=<ISO-8601>&end=<ISO-8601>` to select an inclusive/exclusive
  timezone-aware range of up to eight days; range requests default to a limit
  of `500`
- `all=true` to return the complete nutrition history for an explicit export;
  it cannot be combined with date, range, or limit parameters

Use either `date` or `start`/`end`, not both. Range responses include
`pagination.start`, `pagination.end`, `pagination.limit`, and
`pagination.truncated`.

The AI settings catalog includes these presets alongside the previously supported models.

- OpenAI offers GPT-6.2 Sol, GPT-6.2 Astra, and GPT-6 Luna.
- Mistral AI offers Mistral Large 4.
- Claude (Anthropic) offers Sonnet 5.5, Opus 5.5, and Haiku 5.5.

Enter an exact model ID to select a model outside the presets. Janus checks the model with the account's stored provider key before saving. Choose a model that supports structured responses for nutrition and function calling for Finance Ask.

Existing users without saved AI settings default to OpenAI and `gpt-5.6-sol`. Selecting a provider does not delete any other provider's key. Meal analysis requests never fall back silently: when the selected provider has no stored key, the API returns `409 provider_key_required`.

Credential setup authenticates keys with provider model-metadata endpoints and
does not spend inference tokens. A key can be stored when the provider reports
that billing or credit is required; the successful response includes a
non-fatal `provider_billing_required` warning. Meal analysis requests return `402 provider_billing_required` when the account has no
available credit or has reached its spending limit. Authentication, permission,
rate-limit, and provider-availability failures remain distinct.

Deployments that introduce account generations invalidate older JWTs without an
`account_id` claim. Existing users must sign in once; a successful password
login atomically assigns the legacy account an ID and issues a new token.

### Example nutrition entry

```json
{
  "items": [
    {
      "food": "Scrambled eggs",
      "portion": "2 large eggs",
      "calories": 180,
      "protein_g": 13
    }
  ],
  "eaten_at": "2026-07-22T12:30:00Z",
  "source_message": "I ate two scrambled eggs"
}
```

The API recalculates total calories and protein from the submitted items. Meal analysis is an estimate and is not saved automatically.

An optional UUID `client_request_id` makes nutrition creation idempotent. Janus
API derives an account-scoped document ID from it and returns the existing
entry when a client retries, preventing duplicate records after an ambiguous
network failure.

### Account data export

`GET /api/auth/account/export` returns the authenticated account's profile, AI selection, habits and check-ins, nutrition history, and finance rules and versions as a JSON attachment. It includes the imported ledger and net-worth report when a snapshot is available. If no snapshot is available, the response omits the ledger and sets `finance.ledger_included` to false. The endpoint does not initiate a Sheets import or export passwords, API keys, or connection tokens.

## Web Push reminders

Generate deployment-safe VAPID values once:

```bash
python scripts/generate_vapid_keys.py
```

Store the printed values as `VAPID_PRIVATE_KEY`, `VAPID_PUBLIC_KEY`, and
`PUSH_CRON_SECRET` secrets; do not commit their output. Set `VAPID_SUBJECT` to
an administrator `mailto:` or HTTPS contact.

The deployment workflow passes those four GitHub Actions secrets to Cloud Run
and creates or updates a Cloud Scheduler job that invokes the internal endpoint
every five minutes. Each enabled account stores an `HH:MM` reminder time and
IANA timezone. Dispatch uses an atomic, expiring per-user claim so overlapping
scheduler attempts do not send the same daily reminder twice. Failed batches
release the claim for a later retry; HTTP 404/410 Push responses remove expired
subscriptions.

Push payloads are intentionally generic and contain no meal or nutrition data.
Subscription endpoints and key material are never returned by the settings
endpoint. Disabling reminders stops delivery before the browser subscription
is removed. Account deletion removes all subscription documents.

## AI credential security

- Each user supplies their own OpenAI, Mistral AI, and/or Anthropic API key.
- The selected provider authenticates a new key through model metadata before an existing credential is replaced.
- Credit availability is checked during real AI requests rather than stored as durable credential state.
- The plaintext key is encrypted with Cloud KMS and is never returned by the API.
- Firestore stores each provider separately with only ciphertext, the last four characters, version metadata, and timestamps.
- New KMS additional authenticated data includes the normalized user email and provider, binding ciphertext to both.
- Legacy OpenAI ciphertext remains decryptable with its original user-bound authenticated data.
- The plaintext key is decrypted only when Janus API calls the selected provider.
- Credential operations fail closed if Firestore or KMS is unavailable.
- JWTs and guarded data operations carry an immutable account ID, so a token or in-flight request from a deleted account cannot cross into a newly registered account with the same email.
- Account deletion marks the user first; credential and nutrition writes transactionally require the matching live, non-deleting parent account so concurrent requests cannot recreate orphaned data.
- Deletion cleanup is idempotent and generation-bound. Failed deletions remain marked for an authenticated retry, and stale markers resume cleanup automatically.
- Account deletion removes all encrypted provider credentials and all nutrition entries.
- Account deletion also removes Web Push subscriptions; reminder settings disappear with the user document.

Protected data is scoped through the authenticated email. The API currently allows cross-origin requests to `/api/*` from any origin while restricting methods and headers. Replace the wildcard with an origin allowlist before moving to cookie-based authentication.

## Tests

The 282 allowed habit icons are defined in `core/habit_icons.json`, generated alongside the frontend's searchable icon catalog. Janus uses this catalog to validate habit creation and updates. To update both catalogs, run `node scripts/generate-habit-icons.mjs ../janus-api/core/habit_icons.json` from the unified Nyx checkout. Existing icon IDs remain valid.

Aether state is stored in `users/{email}/aether/state`; dated check-ins are separate `users/{email}/habit_checkins/{habit_id}_{date}` documents. State is bounded to 100 habits, 50 categories and 50 groups, with a byte-size guard below Firestore's document limit. Every read/write transaction checks the account generation and deletion marker. Cleanup is batched and retryable. The local in-memory fallback follows the same rules; configured Firestore failures fail closed.

Habit input uses `name`, optional `description`, allowlisted `icon`, `colour` as `#RRGGBB`, unique `days` integers (0=Monday through 6=Sunday), nullable `category_id` and `group_id`, and a `start_date` from today through the next ten years. Updates accept these editable fields except start date, plus `archived` and `order`. Schedule/archive revisions are server-owned and take effect tomorrow or on a future start date. Check-ins require a strict boolean `completed`. Future and pre-start check-ins are rejected, and an unscheduled day cannot be completed. Janus ignores the legacy `note` field on incoming writes and omits it from check-in responses and exports.

The old `/api/workouts` and `/api/workouts/*` routes are retired and return 404. Guarded account deletion still purges historical workout documents.

Streaks count consecutive scheduled completions, skip unscheduled dates, and treat an unfinished today as pending. The last-30-day rate includes elapsed scheduled dates and a completed today. Bootstrap statistics read the account's full check-in history for exact lifetime streaks; calendar range requests query only the requested dates.

Run the complete test suite:

```bash
python -m unittest discover -s tests -v
```

The tests cover authentication, provider/model selection, three-provider key isolation, ownership isolation, nutrition CRUD, deterministic total calculation, all provider adapters, API-key lifecycle behavior, and KMS user/provider binding.

## Docker

Build and run the production image:

```bash
docker build -t janus-api .
docker run --rm -p 8080:8080 \
  -e JWT_SECRET_KEY=replace-with-a-long-random-secret \
  -e OPENAI_MODEL=gpt-5.6-sol \
  -e MISTRAL_MODEL=mistral-small-2603 \
  -e ANTHROPIC_MODEL=claude-sonnet-5 \
  -e AI_KMS_KEY_NAME=projects/PROJECT_ID/locations/REGION/keyRings/janus-gate/cryptoKeys/user-openai-keys \
  janus-api
```

The container runs as a non-root user, listens on port `8080`, and checks `/health`.

## Google Cloud deployment

The workflow in [`.github/workflows/deploy.yml`](.github/workflows/deploy.yml) tests the application and deploys it from source to Google Cloud Run in `europe-west1`.

Configure these GitHub Actions secrets:

| Secret | Purpose |
| --- | --- |
| `GCP_SA_KEY` | Authenticates the deployment workflow to Google Cloud |
| `JWT_SECRET_KEY` | Signs production JWTs |
| `VAPID_PRIVATE_KEY` | Signs outgoing Web Push messages |
| `VAPID_PUBLIC_KEY` | Sent to browsers when they subscribe to Web Push |
| `VAPID_SUBJECT` | Contact `mailto:`/HTTPS URL required by the Web Push protocol |
| `PUSH_CRON_SECRET` | Shared secret the Cloud Scheduler job sends as `X-Cron-Secret` to authorize `/api/internal/push/reminders` |

The workflow also creates or updates a Cloud Scheduler job (still named `nyx-push-reminders`, a pre-rename name kept because renaming it has no functional benefit) that calls that endpoint every five minutes, but only when `PUSH_CRON_SECRET` is set.

The Cloud Run runtime service account needs:

- Firestore access for users, credentials, nutrition entries, workout history, and flashcards
- `roles/cloudkms.cryptoKeyEncrypterDecrypter` on the configured KMS key

The workflow grants that KMS role directly on the existing, legacy-named key
`projects/PROJECT_ID/locations/europe-west1/keyRings/janus-gate/cryptoKeys/user-openai-keys`
before deployment. The key ring retains its pre-rename resource ID so existing
encrypted credentials remain usable. The workflow assumes the key ring and symmetric key already exist and
does not create or rotate either one. The identity behind `GCP_SA_KEY` must be
allowed to read and update that key's IAM policy.

The deployment sets `OPENAI_MODEL`, `MISTRAL_MODEL`, `ANTHROPIC_MODEL`, and `AI_KMS_KEY_NAME`. The service still accepts the legacy `OPENAI_KMS_KEY_NAME` during migration. Shared provider API keys are not required because every user supplies their own keys.

## Project structure

Code is separated by responsibility: `routes` handles HTTP, `core` contains business rules and validation, and `services` coordinates external APIs and persistence. Finance has its own folder in each layer so its related files stay together.

```text
app.py                              Application factory and entry point
routes/
  auth.py, ai_settings.py            Shared login and AI account settings
  habits.py, nutrition.py, push.py   Habits, nutrition and reminders
  health.py                         Health check and API index
  finance/
    __init__.py                     Registers the finance blueprint
    shared.py                       Authentication gate, errors, request helpers
    connection.py                   Workbook connection and migration endpoints
    rules.py                        Rule CRUD, CSV imports and version history
    reports.py                      Sync, ledger, dashboard and other reports
    chat.py                         Ask endpoint and provider error handling
core/
  finance/
    calculations.py                 Canonical accounting and report aggregates
    sheets.py                       Ledger column/date/money parsing
    rule_engine.py                  Rule validation, matching and dry runs
    rule_csv.py                     Rule CSV interchange
    chat.py                         Read-only AI context and prompt preparation
  auth_service.py, request_auth.py   Passwords, JWTs and account identity
  habit_service.py, habit_icons.py   Habit validation, schedules and streaks
  nutrition_service.py              Nutrition validation and totals
  push_service.py                   Reminder settings and subscription validation
services/
  finance/
    sync.py                         Import orchestration and snapshot lifecycle
    connection.py                   Workbook approval and access verification
    identity.py                     Keyless reader credentials and token renewal
    sheets.py                       Read-only Google Sheets HTTP client
  firebase/
    finance/
      connections.py                Account/workbook bindings and connection state
      rules.py                      Transactional rule storage and history
    users.py, account_state.py       Account lifecycle and deletion guards
    habits.py, nutrition.py, push.py Feature persistence
    legacy_data.py, workouts.py      Historical data cleanup on account deletion
    openai_credentials.py           Stored credentials for all AI providers
    core.py, db_state.py            Firebase initialization and local stores
  firebase_service.py               Shared Firebase API used by existing apps
  ai_*.py, *_service.py              AI adapters, credentials, logging and Web Push
scripts/                            One-time provisioning and administrator tools
run_demo.py                         Synthetic Janus development harness
start_local_demo.py                 Starts the sibling Janus and Minerva demos
tests/                              Accounting, API and lifecycle regression checks
```

For a finance change, start with its endpoint under `routes/finance`, follow the calculation into `core/finance`, or the import/Google request into `services/finance`. Firestore writes belong under `services/firebase/finance`. Source workbook values and guarded legacy-data deletion remain part of the existing contracts.

## Related projects

- [Nyx](https://github.com/DonalGeraghty/nyx) — unified React frontend and rollout instructions
- [Aether](https://github.com/DonalGeraghty/aether) — standalone habits frontend
- [Minerva](https://github.com/DonalGeraghty/minerva) — standalone finance frontend

## Overall architecture

Nyx and Janus run as separate Cloud Run services in the same Google Cloud project (`donal-geraghty-home`, region `europe-west1`).

```text
Nyx (React/Vite, Cloud Run)
  └─ Janus API (Flask, Cloud Run)
       ├─ Firestore (accounts, credentials, habits, nutrition, and finance rules)
       ├─ Cloud KMS (provider-key encryption)
       ├─ Google Sheets (read-only finance ledger)
       └─ OpenAI / Mistral AI / Anthropic (using each account's selected key)

Cloud Scheduler calls Janus for Web Push reminders.
```

- Nyx serves its static Vite build with nginx and connects to Janus through the `VITE_JANUS_API_URL` build-time variable. The Nyx repository owns the frontend deploy and legacy redirect configuration.
- Janus API deploys differently: `.github/workflows/deploy.yml` runs `gcloud run deploy --source .`, which lets Cloud Build produce the container directly from source, so there is no separate Artifact Registry push step and no Workload Identity Federation — authentication uses only the static `GCP_SA_KEY` secret.
- Nyx calls the habit and check-in endpoints, `/api/nutrition/*`, and `/api/finance/*` under one Janus session. Workout and retired integration records are retained for guarded account-deletion cleanup.
- Two pieces of infrastructure still carry pre-rename names from when this service only served Nyx: the KMS keyring `janus-gate` (kept because existing encrypted credentials are bound to its resource name) and the Cloud Scheduler job `nyx-push-reminders` (renaming it has no functional benefit, since it now dispatches reminders for every app's users).

## Finance code organization

Reports and Ask share `services/finance/evidence.py` for owner-scoped snapshots and current rules. The bounded agent loop lives in `core/finance/chat.py`; `core/finance/agent_queries.py` validates tools and calculates results against one interpreted snapshot. `services/ai_tools.py` translates result messages into each provider protocol. Provider-neutral key validation lives in `services/ai_validation.py`; each provider adapter retains its own SDK calls and error handling.

## Finance agent limits

The agent allows three query rounds, at most six executed queries (two per round), then one final-answer call with tools disabled. Results are capped at 8,000 UTF-8 bytes each and 24,000 bytes across the turn. Oversized results are withheld with a request to narrow the query, rather than silently dropping rows or totals. Individual transaction pages contain at most 15 rows; breakdown pages at most 20. Date ranges are whole months, with explicit ranges capped at 240 months. A 75-second orchestration deadline and per-call SDK timeouts cap provider work; automatic SDK retries are disabled for these turns. Unknown tools, account selectors, unsupported filters and invalid ranges return safe tool errors. No arbitrary SQL, network or write tool exists.

Provider protocols: OpenAI Responses function calls replay reasoning/output items with encrypted reasoning and `store=False`; Anthropic uses `tool_use`/`tool_result`; Mistral uses assistant tool calls and matching `tool_call_id` messages. Tests mock provider boundaries; no live financial payload is required for verification. The local demo continues to block external AI calls.


## External LLM nutrition API

For trusted external LLM clients, Janus exposes read-only recorded nutrition data. Use Nyx Account to generate a dedicated token (one active token per account; replacement revokes the old one). Supply it via the Authorization: Bearer header, never in the URL or in chat. The token grants nutrition:read only, cannot authenticate normal Janus routes, and can be revoked in Account. No AI provider is called.

- GET /api/v1/external-llm/nutrition/daily?date=YYYY-MM-DD — entries and totals
- GET /api/v1/external-llm/nutrition/today — same for the current Dublin day
- GET /api/v1/external-llm/nutrition/history?start=YYYY-MM-DD&end=YYYY-MM-DD — inclusive daily totals, up to 31 days

Dates use Europe/Dublin, including daylight saving. Empty days have data_status=no_entries (not evidence of fasting). Nutrition figures are recorded estimates. Responses are not cached; raw source messages are omitted. More than 500 entries on a day returns an error rather than incomplete totals. Token management uses the normal account JWT at /api/user/external-llm-nutrition-token (GET status, POST replace, DELETE revoke).

A client must support authenticated HTTP actions or an appropriate connector; the endpoint alone does not grant ordinary ChatGPT chats access.
