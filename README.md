# Janus API

Janus is the Go backend for Nyx and Praxis. It handles accounts, nutrition, habits, and read-only finance reporting from Google Sheets. [Atlas](https://github.com/DonalGeraghty/atlas-docs/blob/main/applications/janus.md) describes the architecture, data ownership and integrations.

## Run locally

Use the Go version in [`go.mod`](go.mod). Start the synthetic demo with:

```sh
go run ./cmd/janus demo
```

Janus listens at `127.0.0.1:5000` by default in demo mode. In a sibling [Nyx checkout](https://github.com/DonalGeraghty/nyx-ui), run `npm ci` and `npm run dev:demo`, then choose **Open local Janus demo**. Demo data resets on restart. The demo uses synthetic data and runs without production credentials.

To run the regular API, copy [`.env.example`](.env.example) to `.env` and run `go run ./cmd/janus`. Use `JANUS_STORAGE=memory` for temporary local storage, or Google Cloud Application Default Credentials when connecting to a development Firestore project.

## Check a change

```sh
go test ./...
go vet ./...
```

Set `FIRESTORE_EMULATOR_HOST` to include Firestore compatibility tests locally. [CI](.github/workflows/ci.yml) runs the race detector with the emulator and builds the container.

The CLI starts at [`cmd/janus`](cmd/janus). HTTP handlers and storage live in [`internal/app`](internal/app), with [API contract fixtures](internal/app/testdata/api_contract.json). Password verification lives in [`internal/auth`](internal/auth), and ledger calculations in [`internal/finance`](internal/finance).

## Release

The [release workflow](.github/workflows/deploy.yml) uses Workload Identity Federation, pushes the image to Artifact Registry, updates the existing Cloud Run service image, and checks `/health`. [Olympus](https://github.com/DonalGeraghty/olympus-infra) manages runtime settings, including the pinned Secret Manager reference for the session signing key.

See Atlas for [finance setup and reporting](https://github.com/DonalGeraghty/atlas-docs/blob/main/integrations/finance.md), [transient meal photos](https://github.com/DonalGeraghty/atlas-docs/blob/main/architecture/data.md#transient-meal-photos) and [external nutrition access](https://github.com/DonalGeraghty/atlas-docs/blob/main/integrations/mcp.md).
