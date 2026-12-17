# Straddle CLI

Use Straddle's Pay by Bank and Embed APIs from your terminal, scripts, or coding agent. The `straddle` command also syncs payment data to a local SQLite store for search, reconciliation, return analysis, and cashflow reports.

## Install

On macOS with Homebrew, install the CLI and check its version:

```sh
brew install straddle-build/tap/straddle
straddle --version
```

The version command prints `straddle` followed by the installed version.

With Node.js 18 or later, use npm on macOS, Linux, or Windows:

```sh
npm install -g @straddlecom/cli
straddle --version
```

To inspect the commands without a global installation:

```sh
npx @straddlecom/cli --help
```

Both installation methods use a prebuilt binary. See [npm installation details](npm/README.md), [other installation methods](docs/usage.md#install-with-another-method), or [release downloads](https://github.com/straddle-build/straddle-cli/releases) for shell, Go, and source builds.

## Try an offline command

Print the supported sandbox outcomes before configuring an API key:

```sh
straddle sandbox outcomes --json
```

The result contains `customers`, `paykeys`, and `charges_payouts` arrays with the outcome values used in sandbox tests. This command reads the CLI's built-in reference.

## Authentication

Log in to Sandbox from your browser with PKCE:

```sh
straddle auth login
```

On SSH or headless sessions, pass `--paste` to copy a one-shot code from the browser. `auth login` provisions Sandbox credentials only, saves them under `[environments.sandbox]` in `config.toml`, and records non-secret workspace metadata in `platform.toml`.

To write your saved Sandbox credentials to a gitignored `.env` file for local development:

```sh
straddle auth write-env --file .env.local
```

You can also supply a key via `STRADDLE_API_KEY` or pipe one into `config.toml` without putting it in shell history or process arguments:

```sh
export STRADDLE_API_KEY="YOUR_SANDBOX_API_KEY"
export STRADDLE_ENVIRONMENT=sandbox

op read "op://Vault/Straddle/api-key" | straddle auth set-token --stdin
op read "op://Vault/Straddle/prod-api-key" | straddle auth set-token --env production --stdin
```

Sandbox is always the default environment (`--env` overrides `STRADDLE_ENVIRONMENT`, which overrides the `sandbox` default). `[environments.sandbox]` and `[environments.production]` are stored separately, and keys whose JWT `environment` claim does not match the target environment are rejected before saving or sending requests. An exported `STRADDLE_API_KEY` takes precedence over a saved token. See [authentication and configuration](docs/usage.md#configure-authentication) for PowerShell, saved credentials, and configuration paths, or the [API authentication guide](https://docs.straddle.com/api-reference/authentication) for key management.

## Choose your account context

Set the integration type that matches your key and application. The CLI saves this choice locally and uses it to decide when to send `Straddle-Account-Id`.

| Integration | Use it when | Command |
| --- | --- | --- |
| Direct account | Your business collects or sends its own payments | `straddle setup --type account` |
| SaaS platform | Your clients own their customers | `straddle setup --type saas` |
| Marketplace | Your platform owns customers across sellers | `straddle setup --type marketplace` |

For SaaS or marketplace integrations, select the embedded account for account-scoped operations. Replace `ACCOUNT_ID` with its account ID:

```sh
straddle use-account "ACCOUNT_ID"
```

`use-account` keeps that selection until you change it. `--account` overrides it for one command. Run `straddle setup` or `straddle use-account` without arguments to inspect the saved context. See [account scoping](docs/usage.md#work-with-embedded-accounts) for the operations each integration type scopes.

## Read sandbox customers

With your sandbox key and account context configured, check connectivity and request one customer:

```sh
straddle doctor
straddle customers list --page-size 1 --data-source live --json
```

The list command returns a JSON response from the sandbox API. An empty list is valid when the selected account has no customers. `doctor` reports configuration and connectivity but does not confirm that your key works. The authenticated list request does.

To verify the key and see what it can do, add `--verify-auth`:

```sh
straddle doctor --verify-auth --json
```

`--verify-auth` sends uncached read-only requests. It reports `auth_verification.status` (`valid`, `invalid`, `wrong_environment`, or `error`) and the `charges`, `payouts`, and `embed` values under `capabilities`. A capability is `null` when the API does not report it. After an HTTP `401` from Sandbox or Production, `doctor` asks the other environment whether it accepts the key, so a `wrong_environment` result names the environment to select.

Every `doctor` run reports `environment_conflict` when `STRADDLE_BASE_URL` sends requests to a different origin than `STRADDLE_ENVIRONMENT` selects. Unset one of the two variables to resolve it. To use `doctor` as a CI check, add `--fail-on` with one of the following levels:

- `error` exits nonzero on any failure, including an environment conflict.
- `stale` also exits nonzero when the local cache is stale.
- `warn` also exits nonzero on any warning.

List commands return one page by default. Add `--all` to fetch the remaining pages. Use each command's help to find its filters:

```sh
straddle customers list --help
```

## Seed Sandbox data

A new Sandbox account has nothing to sync. Create a fixed set of fixtures:

```sh
straddle sandbox seed
```

`sandbox seed` creates a verified customer, a customer in review, an active and a rejected paykey, a paid charge, a charge that fails with R01 (insufficient funds), and a payout (`sandbox_outcome: paid`). It prints each fixture's ID, current status, and whether this run created or reused it, then the commands to run next. Sandbox processes charges asynchronously, usually within 1-2 minutes; run `sandbox seed` again to see updated statuses. After that, `sync`, `pipeline`, `returns`, and `review-queue` have data to show. `reconcile` also needs a funding event: `straddle funding-events create --funding-event-job-type charges` simulates one for the whole account.

Each fixture's `external_id` comes from `--seed-key` (default `default`), so running the command again reuses the existing fixtures instead of creating duplicates. Pass another `--seed-key` for a separate set. SaaS and marketplace platforms need an embedded account for the charges and payouts. The command writes only to Sandbox or a local test server and refuses production, even with `--yes`.

## Sync and investigate payments

Sync data before using local search and analysis:

```sh
straddle sync
straddle reconcile --outstanding --json
```

`sync` reads API resources into the local SQLite store. `reconcile` then lists synced payments that aren't tied to a funding event. Read the sync summary for resources your key couldn't read or that failed to sync.

The store separates data by API environment and acting account. After changing either context, sync that context before using local reports. Synced data can contain customer and payment information; see [local data storage](SECURITY.md#local-data).

The following commands answer common operational questions using synced data.

| Task | Command |
| --- | --- |
| Find payments still in a cancelable state | `straddle pipeline --cancelable --json` |
| Inspect failed and reversed payments | `straddle returns --days 30 --json` |
| Compare charge and payout volume | `straddle cashflow --days 30 --json` |
| Find customers and paykeys awaiting review | `straddle review-queue --json` |
| Find expiring or unblock-eligible paykeys | `straddle expiring --days 14 --json` |

A local report reflects the last sync. Check a payment's current API status before acting on it. See [local data and analytics](docs/usage.md#sync-and-query-local-data) for freshness, strict sync checks, and search options.

## Test your webhook receiver

### Watch and forward new Sandbox events

With a Sandbox API key, watch events as they happen:

```sh
straddle webhook listen
```

Each event prints one line with its type, IDs, status, and time. The CLI never prints payloads.

To deliver the same events to your local webhook route, pass its port and path:

```sh
straddle webhook listen 3001/api/webhooks/straddle --write-env .env
```

The target must be on `localhost`, `127.0.0.1`, or `::1`. Write it as a port (`3001`), a port and path, a host and port (`localhost:3001/webhooks`), or a full `http://` or `https://` URL.

The CLI signs each request with `STRADDLE_WEBHOOK_SECRET`. `--write-env` saves that secret to an env file (generating one if none is configured), reuses an existing valid secret on later runs, and replaces an existing secret only with `--force`. Start or restart your app after saving a new secret. Without `--write-env`, the CLI reads the secret from the environment, or from standard input with `--secret-stdin`. It never prints the secret.

The stream carries new events within the key's scope, including events for other accounts on a platform key. It doesn't register a hosted endpoint or replay missed events. Press Ctrl+C to stop.

### Send signed samples

To check your receiver without connecting to Sandbox, send signed examples:

```sh
export STRADDLE_WEBHOOK_SECRET=whsec_...
straddle webhook fire http://localhost:3000/webhooks
```

`webhook fire` sends `paykey.review`, `paykey.active`, `charge.paid`, `charge.reversed`, and `payout.paid` for one account, customer, paykey, charge, and payout, signed the way Straddle signs them. `--event` picks the events and their order. A delivery passes on a 2xx response. A redirect fails, as it does for Straddle. The command reports each check and exits non-zero when any check fails.

- `--format fifo` sends every event in one ordered batch with `svix-*` headers, for a FIFO endpoint. The default, `standard`, sends one event per request with `webhook-*` headers.
- `--duplicate` redelivers each message with the same message ID and `event_id`. The receiver must accept it again with 2xx.
- `--invalid-signature` also sends a message with a tampered signature. The receiver must reject it with 4xx.

Copy the signing secret shown with your webhook endpoint in the Straddle dashboard. The command reads it from `STRADDLE_WEBHOOK_SECRET`, or from standard input with `--secret-stdin`, and never prints the secret or the signatures. The URL must use HTTPS, or HTTP on `localhost`, `127.0.0.1`, or `::1`.

## Output formats

Commands use human-readable output in a terminal and JSON when piped. Select JSON explicitly for scripts:

```sh
straddle customers list --json
straddle customers list --json --select id,name,status
```

`--select` applies to fields on each returned resource. `--compact` returns a smaller JSON result. See [output and exit codes](docs/usage.md#choose-output-and-handle-errors) for formatting precedence and error handling.

## Use the CLI with an agent

Find a command by capability, then inspect its options:

```sh
straddle which "settlement" --json
straddle reconcile --help
straddle agent-context --pretty
```

`which` returns matching commands from the CLI's capability index. `agent-context` describes the command tree, flags, and selected runtime context as versioned JSON.

For API commands, `--dry-run` validates the inputs and prints the request before you send it:

```sh
straddle customers list --page-size 1 --data-source live --dry-run --agent
```

`--data-source live` keeps this read preview out of the local store. `--agent` defaults to `--json --compact --no-input --no-color`. Explicit flag values override agent defaults. Agent mode does not supply consent: production writes require an explicit `--yes`.

A live production write asks a terminal user to type `yes`. Scripts and agents must pass `--yes` deliberately, for example `straddle customers delete <id> --agent --yes`. Without terminal input, or with `--no-input`, an unconfirmed production write exits 2 without sending the request. Sandbox writes and `--dry-run` previews need no production consent. See the [confirmation design and compatibility changes](docs/production-write-confirmation.md).

The repository's [CLI skill](SKILL.md) teaches coding agents to discover commands and use the CLI. Install it with the [skills CLI](https://github.com/vercel-labs/skills):

```sh
npx skills add straddle-build/straddle-cli
```

For a guided integration that coordinates planning, implementation, and testing, start with [Straddle Wizard](https://github.com/straddle-build/wizard).

## Continue building

Use the following guides for the next task:

- [Read and forward notification events](docs/usage.md#read-and-forward-notification-events) to test a local event handler.
- [Browse and call API endpoints](docs/usage.md#browse-and-call-api-endpoints) to discover the full command tree or use a raw API path.
- [Troubleshoot a command](docs/usage.md#troubleshoot-a-command) for authentication, account context, pagination, and local data issues.
- [Contribute](CONTRIBUTING.md) for development prerequisites and checks, and [Operations](OPERATIONS.md) for contract synchronization and releases.

Report bugs in [GitHub issues](https://github.com/straddle-build/straddle-cli/issues). Use the [security policy](SECURITY.md) to report vulnerabilities. Licensed under [Apache-2.0](LICENSE).
