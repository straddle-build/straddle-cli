# Source map

This page is the fastest way to find the code behind a command.

## Primary packages

- `cmd/straddle/main.go` — CLI entrypoint; hands off to the Cobra command tree.
- `cmd/gen-endpoint/` - API sync generator, endpoint coverage checker, and drift classifier.
- `internal/cli/root.go` — Cobra root command, persistent flags, exit behavior, and shared output rules.
- `internal/cli/straddle_setup.go` — persisted integration type (`account`, `saas`, `marketplace`) and current embedded account helpers.
- `internal/cli/straddle_*.go` — hand-authored analytics, workflow, and reference commands that extend the Straddle API command surface.
- `internal/cli/generated_registry.go` - self-registration hook for generated endpoint command files.
* `internal/cli/bind_surface.go` / `bind_surface_form.go`: generated flag binding, live and dry-run required input validation, structured JSON shape validation, and multipart upload file validation.
- `internal/apisync/` - OpenAPI loading, repo inventory, coverage checks, drift classification, and generic endpoint generation.
- `internal/store/`: SQLite store, migrations, FTS, schema versioning (`store.go`), and in-memory query snapshots (`snapshot.go`).
* `internal/cli/store_scope.go`: local store scope resolution (`--account`, `use-account`, API environment), request-pinned write-through context, and runtime context resolution.
- `internal/straddleacct/policy.go` — `Straddle-Account-Id` decision engine.
- `internal/client/` — HTTP client, streamed multipart request bodies, and response handling.
- `internal/config/` — config loading/saving.

## Command groups worth knowing

### API command families

These command families mirror Straddle API resources. In general:
- `list` retrieves collections
- `get` retrieves one object by id
- `create` sends a new object to Straddle
- `update` modifies an existing object before it is finalized
- resource-specific verbs such as `cancel`, `hold`, `release`, `resubmit`, `review`, `unmask`, and `reveal` expose lifecycle and access-control operations that only make sense for that resource

#### `accounts*`
Manage platform accounts and onboarding.
- `accounts create` — create a new account for a platform integration.
- `accounts get` — fetch one account by id.
- `accounts list` — list accounts for the current integration.
- `accounts update` — update account details.
- `accounts onboard` / `accounts onboard account` — onboarding flow helpers for account activation.
- `accounts simulate` / `accounts simulate create` — sandbox-only simulation helpers for account-related flows.
- `accounts capability-requests list` / `create` — inspect or create capability request records tied to an account.

#### `bridge*`
Create paykeys and bridge sessions from external bank-verification sources.
- `bridge create` — create a paykey from a Quiltt token.
- `bridge create-bank-account-paykey` — create a paykey directly from routing/account numbers.
- `bridge create-plaid-paykey` — create a paykey from a Plaid token.
- `bridge create-speedchex` — create a paykey from a Speedchex token.
- `bridge create-tan` — create a TAN-related bridge object.
- `bridge create-token` — generate a token for the Bridge widget/session.

#### `charges*`
Create and manage debit attempts against customer bank accounts.
- `charges create` — initiate a charge.
- `charges get` — fetch one charge by id.
- `charges list` — list charges.
- `charges update` — update a charge before processing.
- `charges cancel` / `charges cancel charge` — cancel a charge when it is still in a cancelable state.
- `charges hold` / `charges hold charge` — place a charge on hold.
- `charges release` / `charges release charge` — release a held charge.
- `charges resubmit` / `charges resubmit create` — resubmit a charge.
- `charges refund`: refund a paid charge through a linked payout.
* `charges upload-authorization-proof`: stream a proof-of-authorization file (`--file`) as multipart form data.
- `charges unmask` / `charges unmask charges-v1-get` — access an unmasked charge variant.

#### `customers*`
Manage customer identities and review-state operations.
- `customers create` — create a customer and trigger review/risk processing.
- `customers get` — fetch one customer.
- `customers list` — list/search customers.
- `customers update` — update customer details.
- `customers delete` — delete a customer.
- `customers review` / `customers review get-customer` / `update-customer` — review workflow operations.
- `customers refresh-review` / `customers refresh-review update` — refresh review state.
- `customers unmasked` / `customers unmasked get-customer` — access unmasked customer data.

#### `funding-events*`
Inspect settlement and reconciliation records.
- `funding-events create` — sandbox simulation helper for a funding event.
- `funding-events get` — fetch one funding event.
- `funding-events list` — list funding events.

#### `linked-bank-accounts*`
Manage bank accounts linked to an account.
- `linked-bank-accounts create` — create a linked bank account.
- `linked-bank-accounts get` — fetch one linked bank account.
- `linked-bank-accounts list` — list linked bank accounts.
- `linked-bank-accounts update` — update a linked bank account.
- `linked-bank-accounts cancel` / `linked-bank-accounts cancel update` — cancel a linked bank account or change its cancel state.
- `linked-bank-accounts unmask` / `linked-bank-accounts unmask get-linked-bank-account-unmasked` — access an unmasked variant.

#### `organizations*`
Manage organization records.
- `organizations create` — create an organization.
- `organizations get-by-id` — fetch one organization by id.
- `organizations list` — list organizations.

#### `paykeys*`
Manage reusable payment tokens and their lifecycle.
- `paykeys get` — fetch one paykey.
- `paykeys list` — list paykeys.
- `paykeys cancel` / `paykeys cancel update` — cancel or update cancel state.
- `paykeys refresh-balance` / `paykeys refresh-balance update` — refresh balance data.
- `paykeys refresh-review` / `paykeys refresh-review update` — refresh review state.
- `paykeys review` / `paykeys review get` / `paykeys review update` — review workflow operations.
- `paykeys reveal` / `paykeys reveal get` — reveal a paykey when the API allows it.
- `paykeys unblock` / `paykeys unblock update` — unblock a paykey.
- `paykeys unmasked` / `paykeys unmasked get-paykey` — access an unmasked paykey variant.

#### `payouts*`
Create and manage outgoing money movement.
- `payouts create` — initiate a payout.
- `payouts get` — fetch one payout.
- `payouts list` — list payouts.
- `payouts update` — update a payout before processing.
- `payouts cancel` / `payouts cancel payout` — cancel a payout when cancelable.
- `payouts hold` / `payouts hold payout` — place a payout on hold.
- `payouts release` / `payouts release payout` — release a held payout.
- `payouts resubmit` / `payouts resubmit create` — resubmit a payout.
* `payouts upload-authorization-proof`: stream a proof-of-authorization file (`--file`) as multipart form data.
- `payouts unmask` / `payouts unmask payouts-v1-get` — access an unmasked payout variant.

#### `representatives*`
Manage beneficial owners, control persons, and signers for KYC/KYB.
- `representatives create` — create a representative record.
- `representatives get` — fetch one representative.
- `representatives list` — list representatives.
- `representatives update` — update representative details.
- `representatives unmask` / `representatives unmask get` — access an unmasked variant.

### Hand-authored product commands

These are the command families that make this repo more than a direct API wrapper.

- `doctor` — checks config, auth presence, environment variables, API reachability, store access, and platform state, and reports a `STRADDLE_BASE_URL` override that conflicts with `STRADDLE_ENVIRONMENT`. `--verify-auth` verifies the key with live read-only requests and reports `charges`, `payouts`, and `embed` capabilities; `--fail-on error|stale|warn` sets the exit gate.
- `sync` — pulls API data into the local SQLite store for offline search and analysis.
- `search` — full-text search over synced data, or API search when the resource supports it.
- `payments` — unified view across charges and payouts for searching/filtering payment activity.
- `reconcile` — match synced payments to funding events and show settled vs outstanding.
- `pipeline` — group synced payments by status and identify cancelable items.
- `returns` — identify failed or reversed payments and rank repeat offenders.
- `review-queue` — show customers and paykeys waiting for review, oldest first.
- `expiring` — show paykeys nearing expiry or blocked-but-unblockable.
- `cashflow` — aggregate money in vs money out over time with daily or weekly buckets.
- `sandbox` — print deterministic sandbox outcomes and test bank details.
- `sandbox seed` — create idempotent Sandbox fixtures (customers, paykeys, charges, a payout) keyed by `--seed-key`; refuses any destination other than Sandbox or loopback.
- `setup` — set the integration type that controls `Straddle-Account-Id` scoping.
- `use-account` — set or clear the current embedded account for platform calls.
- `sql`: run read-only queries against an in-memory snapshot of the local SQLite database for the active scope. See `straddle sql --help` for the accepted query shape.
- `which` — resolve a natural-language capability query to the best matching command.
- `auth` — manage saved authentication state.
- `profile` — save, load, list, show, and delete local CLI profiles.
- `feedback` — collect or list feedback records.
- `tail` — poll a syncable resource endpoint and emit records as NDJSON; use `events tail` for webhook events.
- `events tail` — read notifications from the dashboard's polling endpoint (not the Straddle API): print in order, commit only what was shown or forwarded, optionally forward to a local URL (`internal/cli/events_tail.go`).
- `webhook fire` — send signed Straddle webhook events (standard or FIFO format) to a receiver URL and check each answer, optionally including a redelivery and a tampered signature; reads the secret from `STRADDLE_WEBHOOK_SECRET` or stdin and never prints it; refuses plain HTTP except to loopback (`internal/cli/webhook.go`).
- `workflow` / `workflow archive` / `workflow status` — channel/workflow helpers.
- `api` - inspect API capabilities, browse hidden interfaces, and call raw API paths.
- `import` — import data from a JSONL file via API create/upsert calls.
- `deliver` — route command output to alternate sinks such as files or webhooks.
- `analytics` — umbrella entrypoint for analytics-related helpers.
* `agent-context`: expose CLI metadata and runtime context to agents.
- `channel` and `promoted*` commands — extra workflow/reporting surfaces in the Straddle command tree.

## Supporting directories

- `demo/` — demo recordings and scripts.
- `scripts/` — release packaging and macOS signing/notarization scripts.
- `build/` — build/release-related assets.
- `spec.yaml`: exact OpenAPI artifact retrieved from the pinned Scalar release.
- `contract.lock.json`: Scalar release version, Registry reference, and exact byte digest.
- `manifest.json` — package manifest metadata.
- `.github/workflows/api-sync.yml` - scheduled, manual, and dispatch-driven endpoint sync workflow.
- `.github/dependabot.yml` - weekly Go module and GitHub Actions dependency update grouping.

## How to use this map

If you need to change a command, start with the command's file under `internal/cli/`, then follow its helpers into `internal/store/`, `internal/client/`, or `internal/straddleacct/` as needed.

If you need a fast orientation for a future edit, this page should tell you which file family to inspect first.
