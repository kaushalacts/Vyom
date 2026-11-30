# Contributing to Vyom

Thanks for helping. This guide covers building, testing and getting a change merged.

## Prerequisites

- **Go 1.27+.** Vyom builds without cgo, so no C toolchain is needed.
- Optional: **Docker**, to build the container image (`docker build .`).
- macOS only: the dashboard's JavaScript unit tests run in JavaScriptCore through `osascript`;
  on other systems they are skipped (CI runs them on macOS).

## Build and run

```bash
go build -o vyom ./cmd/vyom
./vyom version
./vyom init                 # creates vyom.yaml and vyom.db in the current directory
./vyom serve                # dashboard and API on http://127.0.0.1:8080
```

`vyom.yaml`, `*.db` and `.env` are git-ignored; keep local data and credentials out of commits.

## Before you open a pull request

CI runs these on every pull request (`.github/workflows/ci.yml`) and all of them are required
to merge, so run them locally first:

```bash
gofmt -l .                                   # must print nothing
go mod tidy -diff && go mod verify
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
go test -race ./...                          # the optimizer tests take a few minutes under -race
CGO_ENABLED=0 go build -tags nodynamic ./cmd/vyom
```

CI additionally cross-builds Linux, macOS and Windows (amd64 and arm64), builds and runs the
container image, and scans for secrets with gitleaks.

`govulncheck` fails when a dependency Vyom actually calls has a known vulnerability. The fix is
usually upgrading that module (`go get <module>@<fixed version> && go mod tidy`).

## Making changes

- **Branch and pull request.** `main` is protected: every change lands through a pull request
  whose checks pass.
- **Tests come with the change.** Bug fixes get a test that fails without the fix. Code that
  talks to a provider is tested against a fake (see `internal/storage/azureblob/fake_test.go`
  and `internal/cdn/akamai/fake_test.go`), never a real account.
- **Commit messages** follow the style in the history: `feat(scope): …`, `fix: …`,
  `chore: …`, `ci: …`, with a body explaining what changed and why.
- **Keep the OpenAPI document current.** A test fails when a route under `/api/` is missing
  from `internal/api/openapi.yaml`, or documented but not routed.
- **Dashboard code** builds the page with `textContent` only: no `innerHTML`, inline scripts,
  inline styles or event-handler attributes. Tests enforce this, and the page's
  Content-Security-Policy would block them anyway.

## Secrets

- Never commit credentials. Vyom stores only the **names** of environment variables that hold
  secrets (`--credential account_key_env=VYOM_AZURE_KEY`), and refuses values that look like
  secrets where a name belongs.
- Test credentials must be obviously fake. A new fake value that looks like a real key needs an
  exact-value entry in `.gitleaks.toml`, or the secret scan fails.
- Never paste real tokens, keys or customer URLs into issues, pull requests or test fixtures.

## Reporting a security issue

Please don't open a public issue. Report it privately through the repository's
**Security → Report a vulnerability** page (GitHub private vulnerability reporting).

## License

Vyom is licensed under the [Apache License 2.0](LICENSE). By contributing, you agree that your
contributions are licensed under the same terms.
