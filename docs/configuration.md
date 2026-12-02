# Configuration

**Priority:** CLI flags → environment variables → config file (`vyom.yaml`) → defaults

Example `vyom.yaml`:

```yaml
database:
  path: "vyom.db"

logging:
  level: "info"
  format: "json"

server:
  host: "127.0.0.1"
  port: 8080

providers:
  cdn:
    id: ""  # references provider in DB
  storage:
    id: ""

scan:
  days_back: 30
  timezone: "UTC"

policy:
  name: "default"

optimization:
  dry_run: true
  concurrency: 2
```

**Secrets are never stored in the config file.** Provider credentials reference environment variable names:

```yaml
credentials:
  client_token_env: "VYOM_AKAMAI_CLIENT_TOKEN"
  client_secret_env: "VYOM_AKAMAI_CLIENT_SECRET"
  access_token_env: "VYOM_AKAMAI_ACCESS_TOKEN"
```

Correlation rules are covered in [how-it-works.md](how-it-works.md#correlation).

## CLI reference

| Command | Does |
|---|---|
| `init` | Create `vyom.yaml` and `vyom.db` |
| `doctor` | Check configuration and provider connectivity |
| `config` | Show or validate configuration |
| `migrate` | Run database migrations |
| `provider` | Add, list, show, remove providers; browse `objects` / `traffic` |
| `policy` | List, show, set, validate optimization policies |
| `correlate` | Preview how CDN URLs map to storage objects |
| `scan` | Fetch traffic and inventory, correlate, score impact |
| `report` | Show scan results as text, JSON or CSV |
| `optimize` | Dry run by default; `--apply` writes copies; `rollback`, `list`, `show` |
| `calibrate` | Built-in vs measured size ratios |
| `token` | Create, list, revoke API tokens |
| `serve` | Start the REST API, dashboard and `/metrics` |
| `version` | Print version information |

Run `vyom <command> --help` for flags.
