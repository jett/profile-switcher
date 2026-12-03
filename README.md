# profile-switcher

Two small programs for working with AWS accounts behind IAM Identity Center
(AWS SSO), for one or more orgs (clients):

| Program | What it does | Network |
|---|---|---|
| `aws-sso-sync` | Signs in to each org's SSO portal, lists the accounts and roles you can use, helps you classify accounts (env, purpose, …), and writes profiles into a marked section of `~/.aws/config` | yes |
| `awsp` | Shows every profile in `~/.aws/config`, grouped by org and your classifications, and sets `AWS_PROFILE` to the one you pick | no |

```
$ awsp
AWS profile
org>
▸   core-prod-data                   acme · env=prod purpose=data · core-prod-data · AdministratorAccess
  * dev-admin                        acme · env=dev purpose=data · sandbox-dev-team-alpha · ...
    alice_sandbox                    acme · env=dev purpose=sandbox · sandbox-dev-team-alice · ...
  ----
    acme    42
    other   1
2/2  ↑/↓ move   →/enter select   type to filter   q/esc quit
```

## Install

Requires the Go version in `go.mod`.

```sh
make install     # go install ./cmd/... → $(go env GOPATH)/bin/{aws-sso-sync,awsp}
# or
make build       # ./bin/aws-sso-sync, ./bin/awsp
```

Add the `awsp` shell function. A program can't change environment variables
in the shell that started it, so the function runs `eval` on what `awsp`
prints:

```sh
# zsh
echo 'eval "$(command awsp shell-init zsh)"' >> ~/.zshrc
# bash
echo 'eval "$(command awsp shell-init bash)"' >> ~/.bashrc
# fish
echo 'command awsp shell-init fish | source' >> ~/.config/fish/config.fish
```

## Getting started

```sh
aws-sso-sync add-org                                  # org name, start URL, region
aws-sso-sync add-dimension env --values sandbox,dev,test,staging,prod
aws-sso-sync add-dimension purpose --values data,network,workload
aws-sso-sync classify                                 # sign in, then classify each account
aws-sso-sync                                          # dry run: shows the profile changes
aws-sso-sync --apply                                  # write them to ~/.aws/config
awsp                                                  # pick one
```

## Configuration

Both programs use one YAML file, `~/.config/profile-switcher/config.yaml`.
You can change the path with `$PROFILE_SWITCHER_CONFIG`, `$XDG_CONFIG_HOME`
or `--config PATH`. Nothing about any org is built into the programs. See
[`config.example.yaml`](config.example.yaml).

```yaml
aws_config_file: ~/.aws/config

dimensions:                       # how accounts are classified, in grouping order
  - name: env
    values: [sandbox, dev, test, staging, prod]
  - name: purpose
    values: [data, network, workload, security]

orgs:
  acme:                       # one per client / SSO portal
    sso_start_url: https://acme.awsapps.com/start
    sso_region: us-west-2
    output: json
    profile_name_template: "{{.AccountID}}_{{.RoleName}}"
    rules:                        # optional: classify by account name
      - account_name_match: "(?i)staging"
        set: {env: staging}
    accounts:                     # written by `classify`, editable by hand
      "111111111111": {name: "Core Prod Data", env: prod, purpose: data}
      "333333333333": {name: "Core Staging", purpose: security}   # env comes from the rule
      "444444444444": {name: "Team Sandbox", env: sandbox, purpose: "-"}
```

**Dimensions.** You can define as many as you like. Each account gets at most
one value per dimension. For each dimension, a value comes from one of three
places:

- **Explicit:** the value set under `accounts`. This always wins.
- **Rule:** the first `rules` entry whose `account_name_match` regexp matches
  the account name.
- **None or unclassified:** `"-"` means you decided "none". A missing value
  means not classified yet, and `classify` will ask about it.

The order of dimensions, and the order of values within each one, controls
grouping and sorting. Values not in the list are allowed and sort after the
listed ones.

| Key (per org) | Default | Meaning |
|---|---|---|
| `sso_start_url` | required | Access portal URL. A trailing `/#/` is removed. |
| `sso_region` | required | Region where IAM Identity Center runs. |
| `sso_session_name` | org name | Name of the `[sso-session]` block. It also keys the token cache. |
| `default_region` | `sso_region` | `region` written to each generated profile. |
| `output` | *(none)* | `output` written to each generated profile. |
| `profile_name_template` | `{{.AccountID}}_{{.RoleName}}` | Go template. Fields: `.Org .AccountID .AccountName .RoleName .Email .Tags.<dimension>`. The result is cleaned to `[A-Za-z0-9._-]`. |
| `rules` | none | List of `{account_name_match, set: {dim: value}}`. |
| `accounts` | none | Account ID → `{name, <dim>: <value>, …}`. |

Classifications only affect profile names if you put `.Tags.<dim>` in the
name template.

## aws-sso-sync

```sh
aws-sso-sync [org...] [--apply] [-v]      # sync profiles; dry run unless --apply
aws-sso-sync classify [org...] [--dimension env,purpose] [--all] [--refresh]
aws-sso-sync add-dimension NAME [--values a,b,c]
aws-sso-sync clean [org...] [--apply]     # remove the marked sections
aws-sso-sync list [org...] [--refresh] [--json]
aws-sso-sync login [org...]
aws-sso-sync add-org [--name --start-url --sso-region --region]
```

Leave out `org` to act on every org in the config.

### classify

`classify` goes through each account that is missing a value for any
dimension:

```
[3/12] Core Prod Data  111111111111
       roles: AdministratorAccess, ReadOnlyAccess
       env: 1) sandbox  2) dev  3) test  4) staging  5) prod
       > 5
       purpose: 1) data  2) network  3) workload
       > +analytics
```

At each prompt you can answer with:

- a number or a listed value
- `n` for none (saved as `"-"`)
- Enter or `s` to skip
- `+name` to create a new value and use it
- `q` or Ctrl-C to quit

Answers are saved to the config after each account. Your own comments in the
config are kept.

Options:

- `--dimension purpose` asks only about that dimension. Use it after adding a
  new dimension.
- `--all` goes through accounts that are already classified, showing their
  current value in brackets.
- `--refresh` gets the account list from SSO instead of reusing the list from
  the last sync.

If no dimensions exist yet, `classify` asks you to create the first one.

### sync

For each org, sync owns one block of `~/.aws/config`. Profiles are grouped by
the first dimension, and each one has a comment with its account name and
values:

```ini
# BEGIN aws-sso-sync: acme
# Managed by aws-sso-sync for org "acme" (...)
[sso-session acme]
...
# ===== env: prod =====

# Core Prod Data (111111111111)  env=prod purpose=data
[profile 111111111111_ReadOnlyAccess]
sso_session = acme
sso_account_id = 111111111111
sso_role_name = ReadOnlyAccess
region = us-west-2
# END aws-sso-sync: acme
```

- Every run rebuilds the block from SSO. Roles you've lost access to
  disappear from it.
- Nothing outside the markers changes. If a profile with the same name already
  exists elsewhere in the file (for example one you wrote by hand), sync skips
  it and leaves yours alone. The same goes for an existing
  `[sso-session <name>]`.
- Before each write, the old file is copied to
  `~/.aws/config.aws-sso-sync.bak`. The write is atomic and follows symlinks.

### clean

`clean` removes the marked block, markers included, for the given orgs. With
no org given, it removes every block in the file, including blocks for orgs no
longer in the config. Like sync, it only shows what it would do until you add
`--apply`.

### Signing in

Sign-in uses the browser device-code flow. The token is cached in
`~/.aws/sso/cache/` in the AWS CLI's format, under both the sso-session name
and the start URL. So the generated profiles and your existing profiles that
set `sso_start_url` directly all work after one sign-in.
`aws sso login --sso-session acme` works too.

## awsp

`awsp` walks you through **org → each dimension (in config order) → account
→ role**, one level at a time. If one role has several profiles (for example
`111111111111_AdministratorAccess` and a hand-written `core-prod-data`), a last
**profile** level lets you pick one.

| Key | Action |
|---|---|
| ↑ / ↓ (also PgUp/PgDn, Home/End) | move |
| → or Enter | select and go to the next level; at the last level, pick the profile |
| ← | back one level (the cursor returns to your previous choice) |
| typing | filter the current level; Backspace deletes |
| q | quit (only when no filter is typed; once you're typing, `q` is part of the filter) |
| Esc | clear the filter, or quit if there is none |

- **Recent profiles:** the first menu starts with your 5 most recently selected
  profiles, then a `----` line, then the choices. The cursor starts on the most
  recent one, so Enter re-selects it. Picking a recent profile selects it
  directly. Typing filters the recent profiles too. The history is kept in
  `~/.local/state/profile-switcher/awsp-history.json` (or under
  `$XDG_STATE_HOME`). Every way of selecting a profile updates it.
- **Skipped levels:** a level with only one choice, such as a single org or a
  purpose with one account, is selected automatically and skipped in both
  directions. The **role** level is the exception: it is always shown, even
  with one role, so you see which role you're about to use. (Profiles without
  a role, like `localstack`, skip it.)
- **What each choice shows:** the number of profiles under it. `*` marks the
  path to the current `AWS_PROFILE`, and the cursor starts there.
- **Labels for missing values:** `(unclassified)` means not classified yet.
  `(none)` means classified as `"-"`. Profiles outside any org (e.g.
  `localstack`) are under `other`.

```sh
awsp                           # step-by-step selector
awsp env=prod                  # filter first: the selector starts with only prod profiles
awsp env=prod purpose=data     # exact dimension values; also org=NAME
awsp core-prod                 # plain words match anywhere (org, values, account, ID, role, profile)
awsp -f [filter...]            # flat fuzzy list of all profiles instead
awsp -u                        # unset AWS_PROFILE
awsp list [filter...]          # print the table
```

- If only one profile matches the filters, `awsp` selects it without showing
  anything.
- `awsp` lists every profile in the AWS config file, including hand-written
  ones. Profiles whose SSO start URL matches an org are classified by the same
  rules as everything else.
- Account names come from the last `aws-sso-sync` run, or from the `name`
  saved by `classify`. `awsp` itself never calls AWS. The run saves them in
  `~/.local/state/profile-switcher/inventory-<org>.json` (or under
  `$XDG_STATE_HOME`). Rules match account names, so if that file is missing,
  most profiles show as `(unclassified)`: run `aws-sso-sync list --refresh` to
  fetch it again.
- After you pick, `awsp` warns if that org's SSO sign-in has expired, or if
  `AWS_ACCESS_KEY_ID` is set (it would take precedence over the profile).

## Development

```sh
make test    # go vet + go test
make build
```

See [AGENT.md](AGENT.md) for the code layout and the rules to keep.
