# AGENT.md

Guidance for coding agents working in this repo. README.md describes
user-facing behaviour.

## What this is

Two Go programs that share one config file
(`~/.config/profile-switcher/config.yaml`). The config defines:

- global `dimensions`: ways of classifying accounts, such as `env` and
  `purpose`, each with an ordered list of values;
- `orgs`, one per client or SSO portal;
- for each org, `accounts` (account ID → `{name, <dim>: value}`) and optional
  name-matching `rules`.

The two programs:

- `cmd/aws-sso-sync` talks to IAM Identity Center. It signs in, lists
  accounts and roles, and writes profiles into marked sections of
  `~/.aws/config`. It also edits the YAML config through `add-org`,
  `add-dimension` and `classify`.
- `cmd/awsp` works offline. It reads `~/.aws/config`, groups profiles by org
  and then by each dimension, and prints `export AWS_PROFILE=…`. A shell function from
  `awsp shell-init` runs `eval` on that output.

## Design decisions (and why)

These were chosen on purpose. Don't undo them without asking.

- **Two programs, not one.** Syncing needs the network and writes files;
  selecting must be instant and offline.
- **Profiles go in marked sections of `~/.aws/config`.** Existing profiles
  follow naming conventions that infra scripts rely on, so the tool never
  renames or removes anything outside its own block. Generated names default
  to `{{.AccountID}}_{{.RoleName}}`, the existing convention. Hand-written
  profiles with the same name win, and the generated one is skipped.
- **No alias template.** There is one name template per org, not a second
  "friendly" name. Readability comes from the `awsp` selector instead.
- **Classification uses generic dimensions,** not a fixed env field. This
  started as an optional env and became dimensions when purpose was needed
  too. Classify by rules where names follow a pattern, and explicitly
  (`classify`, or by hand) for the exceptions.
- **The selector is step by step** with arrow keys (← back, →/Enter select),
  shows recent profiles first, and always shows the role level.

## Status

- Everything above is implemented and covered by `make test`, except
  `internal/sso`, which needs live AWS (see Commands).
- Idea not yet built: `awsp` could list roles from the sync inventory that
  have no profile in the AWS config yet, with a hint to run sync.

## Layout

| Path | Responsibility |
|---|---|
| `cmd/aws-sso-sync/main.go` | Subcommands `sync` (default), `classify`, `add-dimension`, `clean`, `list`, `login`, `add-org`. `planSection` builds an org's marked section and the diff. `classifier` runs the interactive prompts |
| `cmd/awsp/main.go` | `loadTable` builds classified rows from the AWS config file. Also filtering (`word` and `dim=value`), the fuzzy picker, `list` and `shell-init` |
| `cmd/awsp/history.go` | Recently selected profiles, stored in `$XDG_STATE_HOME/profile-switcher/awsp-history.json` (default `~/.local/state`). `cmdSelect` records every pick. `browse` shows the first 5 above a `----` separator on the first level |
| `cmd/awsp/browse.go` | Step-by-step selector (the default). `nav` is the pure state machine: levels, auto-skipping single-choice levels (except levels marked `always`, which is the role level), and back. `browser` draws it with tcell on /dev/tty. Test the logic in `browse_test.go`, not the drawing |
| `internal/config/config.go` | Config structs and validation. `Org.Classify` applies explicit values, then rules, then leaves the rest unclassified. Also `Dimension.Rank` for sort order and the profile name template |
| `internal/config/edit.go` | Comment-preserving YAML edits through `yaml.Node` (`AddOrg`, `AddDimension`, `SetAccount`) |
| `internal/awsconfig` | Lenient parser for the AWS config file, plus `ReplaceManaged` and `RemoveManaged` for the `# BEGIN/END aws-sso-sync: <org>` blocks |
| `internal/sso/token.go` | OIDC device-code sign-in, refresh, and the AWS-CLI-compatible token cache. `TokenUsable` is an offline expiry check |
| `internal/sso/inventory.go` | Calls `ListAccounts` and `ListAccountRoles` (8 at a time) and saves the per-org inventory to `$XDG_STATE_HOME/profile-switcher/` (default `~/.local/state`; not the cache dir, which cleanup tools empty). Falls back to reading the old `os.UserCacheDir()` location |
| `internal/cli` | Flag parsing that allows flags after arguments; prompts written to stderr |
| `config.example.yaml` | Example config. Org-specific values belong here and nowhere in code |

## Invariants — do not break

- **No hardcoded org settings.** Start URLs, regions, org names, dimension
  names and their values come only from the config file. Prompt text can show
  examples, but the code must not use them as defaults.
- **Never edit `~/.aws/config` outside the marker lines.** The only writers
  are `awsconfig.ReplaceManaged` and `awsconfig.RemoveManaged`, and both work
  line by line. Never re-serialize the file. Sync skips profile names and
  `[sso-session]` names that are defined outside its block. Writes go through
  `awsconfig.WriteFile`, which is atomic, follows symlinks, keeps permissions
  and makes a `.aws-sso-sync.bak` backup.
- **Dry run by default.** `sync` and `clean` change files only with `--apply`.
- **awsp must not call AWS.** It reads only local files: the AWS config, the
  YAML config, the inventory and the token cache.
- **The selector's levels and keys:** the levels are org → dimensions →
  account → role → profile. ← means back, →/Enter means select, and typing
  filters. `q` quits, but only while the filter is empty. Don't bind any other
  letters to actions, because letters go to the filter.
- **awsp stdout is evaluated by the shell.** In select mode, only the final
  `export`, `unset` or `set -gx` line goes to stdout. Everything else goes to
  stderr. The `shell-init` function runs `list`, `shell-init` and `help`
  directly, without `eval`. Keep that list in sync if you add subcommands.
- **The token cache must stay compatible with the AWS CLI and SDKs.** Keep the
  JSON field names, the RFC3339 UTC times and the `sha1(key)` filenames. The
  key is the sso-session name, and the start URL for legacy profiles. Both
  entries are written.
- **Classification values:** `""` (missing) means unclassified, and
  `config.None` (`"-"`) means deliberately none. `classify` only asks about
  unclassified dimensions unless `--all` is given. The account key `name` is
  reserved (`config.NameKey`). Dimension names must match `^[a-z][a-z0-9_]*$`
  so they work in `{{.Tags.<dim>}}`.
- **Ctrl-C must always work.** `aws-sso-sync` catches SIGINT through
  `signal.NotifyContext`, so anything that waits must watch `ctx`. Read
  interactive input only through `cli.NewPrompter(ctx)`, which returns
  `cli.ErrInterrupted`; `main` turns that error into exit code 130. Never read
  `os.Stdin` directly.
- **Keep comments in the YAML config.** Edit it only through `yaml.Node`
  helpers in `edit.go`. `saveDoc` re-parses the result before writing. Account
  IDs are written double-quoted because of leading zeros.

## Commands

```sh
make test     # go vet ./... && go test ./...
make build    # ./bin/aws-sso-sync, ./bin/awsp
gofmt -l .    # must print nothing
```

`internal/sso` has no unit tests because it calls live AWS. To test it by
hand: `./bin/aws-sso-sync list --refresh` (opens a browser), then
`./bin/aws-sso-sync` (dry run). Test `clean` and `sync --apply` with
`--config` pointing at a temporary config whose `aws_config_file` is a scratch
file, never the real `~/.aws/config`.

## Conventions

- Standard library first. Current dependencies: aws-sdk-go-v2 (`sso`,
  `ssooidc`), go-fuzzyfinder (the `-f` flat list), tcell and go-runewidth
  (the step-by-step selector; go-fuzzyfinder already depends on both),
  yaml.v3, x/sync, x/term. Don't add a CLI
  framework.
- The YAML decoder rejects unknown keys. When adding a config key, update the
  struct, `finalize()`, `config.example.yaml` and the README table together.
- Wrap errors with context. Each `main` prints them once, prefixed with the
  program name. When the user cancels the picker in `awsp`, it exits with
  code 130.
