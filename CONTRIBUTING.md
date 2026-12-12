# Contributing to Microvault

Thanks for helping. Microvault is the platform: the Soroban contracts, the
Stellar client, the payment, mobile and compliance packages, and the developer
docs in [docs/](docs/README.md). Most new integrations (a payment rail, an SMS
gateway, a pinning service) arrive as a package here.

## Before you start

- **Sign the CLA.** Every contributor signs the Contributor License Agreement
  once. A bot checks it when you open a pull request and walks you through
  signing if needed. See the README for why we ask.
- **Open an issue before a large change**, such as a new provider, a new
  package or a schema change, so we can agree on its shape before you write
  it.
- **Report security problems privately** to the maintainers, never in a
  public issue or pull request.

## Setup

You need Go (the version in `go.mod`), Docker, [pre-commit](https://pre-commit.com)
and [golangci-lint](https://golangci-lint.run). Build golangci-lint with the
same Go version the modules target, or it refuses to load the config.

Then:

```bash
pre-commit install   # golangci-lint, go mod tidy, gitleaks, whitespace checks
make help            # every target
make up              # Postgres, Redis, migrations and the core service with live reload
```

`make up` reads a `.env` file in the repo root; the compose file names every
variable it requires. Never commit a `.env` file or any key, token or
credential. The gitleaks hook blocks most of them, but don't rely on it.

## Branches and pull requests

- `testnet` is the default branch and where all work lands. Branch from it and
  open your pull request against it.
- Name branches `testnet-<topic>`, e.g. `testnet-nirium-provider`.
- Keep one change per pull request. Split a large change into a safe,
  additive part and a riskier part rather than sending both together.
- Other branches (`staging`, mainnet releases) are managed by the maintainers.

## Commits

Write commit subjects as `type(scope): summary`, lowercase, saying what the
change does:

```
feat(ussd): send the accepted loan terms, language and accept time with the loan request
fix(stellar): measure payments by transfer events so path payments count
feat(chipper): collect repayments through Chipper orders
docs(ussd): restore formatOwed's doc comment
```

Use `feat`, `fix`, `test`, `docs` or `chore`. The scope is the package or area
(`ussd`, `stellar`, `chipper`, `platform`, …). Add a body when the reason for the
change isn't obvious from the diff. Dependency bumps are handled by
Dependabot and the maintainers.

## How we build integrations: interface first

Every external service sits behind an interface the platform owns. The
interface comes first; each provider is a separate package that satisfies it.

1. **The port package defines the contract** and imports no vendor: its
   types, its interface, and the rules every implementation must follow.
   Callers depend only on it.
2. **Each provider gets its own package** beside or under the port, and is
   the only code that imports that provider's client or speaks its API.
3. **Assert the interface at compile time** in the provider package:

   ```go
   var _ sms.SMSProvider = (*GatewaySMSAdapter)(nil)
   ```

4. **Providers are selected by name, from configuration**, never by type
   switches in calling code. Adding a provider never touches a route, a
   handler or another provider.
5. **New integrations ship off by default** behind a config flag, and are
   turned on per environment.

Worked examples, with the rules specific to each port:

- [Payment relay: adding a provider](docs/relay/README.md#adding-a-provider)
- [Mobile: adding a USSD transport and an SMS transport](docs/mobile/README.md)

## Code conventions

- **Errors** use [`samber/oops`](https://github.com/samber/oops) with the
  package's domain and a code, and wrap the cause. Handle an error once:
  either return it or log it, never both.
- **Logging** uses `slog` with structured attributes. Never log personal
  data: phone numbers go through `phone.Redact`, and names, national IDs and
  credentials are never logged.
- **Comments**: give exported identifiers a short godoc. Elsewhere, comment
  only to explain why something non-obvious is done. Longer design notes
  belong in [docs/](docs/README.md).
- **Migrations** are numbered `up`/`down` pairs under
  `platform/database/migrations`. Never edit one that has been merged; add a
  new one.
- **Build output** never goes in the repo. Build to a path outside it
  (`go build -o /tmp/...`), not with a bare `go build ./cmd/x`.

## Tests

- **Unit tests** run without network or services: fakes for interfaces and
  `httptest` servers for HTTP providers. Never call a live provider from a
  unit test.
- **Integration tests** carry the `integration` build tag and run against
  Postgres (`make test-integration`; the Makefile notes which database it expects).
- **Sandbox tests** against a provider's real sandbox carry their own build
  tag (e.g. `chipper_sandbox`, `daraja_sandbox`) and are run by hand with the
  sandbox credentials.
- A new provider comes with tests for success, a repeated call, each error
  response the provider documents, and a malformed response.

## Before you open the pull request

```bash
make fmt
make lint-new          # lint only what your change touches
make test
make test-integration  # if you touched repositories, migrations or SQL
pre-commit run --all-files
```

Update the docs in [docs/](docs/README.md) for anything a developer or
operator would need to know, such as a new provider, flag or behaviour.

In the pull request description, say what changed and why, how you tested it,
and any new configuration with its default.
