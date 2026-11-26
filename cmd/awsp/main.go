// Command awsp picks a profile from the AWS config file and prints a shell
// command that sets AWS_PROFILE. It works offline: profiles are grouped by
// org and classification dimensions using the shared config file and the account names
// saved by the last `aws-sso-sync`.
//
// A program cannot change its parent shell's environment, so awsp is used
// through the shell function printed by `awsp shell-init`.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	fuzzyfinder "github.com/ktr0731/go-fuzzyfinder"
	"golang.org/x/term"

	"profile-switcher/internal/awsconfig"
	"profile-switcher/internal/cli"
	"profile-switcher/internal/config"
	"profile-switcher/internal/sso"
)

const usage = `awsp - pick an AWS profile and set AWS_PROFILE

Usage:
  awsp [filter...]         pick a profile step by step: org → dimensions → account → role.
                           ↑/↓ move, →/Enter select, ← back, type to filter, Esc quit.
                           Each filter word narrows the choices first:
                             word        substring of org, dimension values, account, ID, role or profile
                             dim=value   exact dimension value, e.g. env=prod purpose=data (also org=NAME)
                           If one profile matches it is selected directly.
  awsp -f [filter...]      flat fuzzy list of all profiles instead of step by step
  awsp -u                  unset AWS_PROFILE
  awsp list [filter...]    print the profiles as a table
  awsp shell-init [zsh|bash|fish] [--name awsp]

Options: --config PATH, --shell zsh|bash|fish

Set up your shell once:
  echo 'eval "$(command awsp shell-init zsh)"' >> ~/.zshrc
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, errCancelled) {
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "awsp:", err)
		os.Exit(1)
	}
}

var errCancelled = errors.New("cancelled")

func run(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "shell-init":
			return cmdShellInit(args[1:])
		case "list":
			return cmdList(args[1:])
		case "help", "-h", "--help":
			fmt.Fprint(os.Stderr, usage)
			return nil
		}
	}
	return cmdSelect(args)
}

func newFlags(name string) (*flag.FlagSet, *string, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	cfgPath := fs.String("config", config.DefaultPath(), "path to config file")
	shell := fs.String("shell", filepath.Base(os.Getenv("SHELL")), "output syntax: zsh, bash or fish")
	return fs, cfgPath, shell
}

// table is every profile in the AWS config file, classified.
type table struct {
	dims []string // dimension names, in configured order
	rows []row
}

// row is one profile from the AWS config file.
type row struct {
	Org, AccountName, AccountID, Role, Profile string
	Tags                                       config.Tags
	orgRank                                    int
	tokenKey                                   string // SSO token cache key
	canRefresh                                 bool
	section                                    *awsconfig.Section
}

func (t *table) header() []string {
	h := []string{"ORG"}
	for _, d := range t.dims {
		h = append(h, strings.ToUpper(d))
	}
	return append(h, "ACCOUNT", "ID", "ROLE", "PROFILE")
}

func (t *table) columns(r row) []string {
	org := r.Org
	if org == "" {
		org = "other"
	}
	cols := []string{org}
	for _, d := range t.dims {
		v := r.Tags[d]
		switch {
		case r.Org == "":
			v = ""
		case v == "":
			v = "?" // not classified yet
		case v == config.None:
			v = ""
		}
		cols = append(cols, dash(v))
	}
	return append(cols, dash(r.AccountName), dash(r.AccountID), dash(r.Role), r.Profile)
}

func (t *table) matches(r row, words []string) bool {
	hay := strings.ToLower(strings.Join(t.columns(r), " "))
	for _, w := range words {
		w = strings.ToLower(w)
		if k, v, ok := strings.Cut(w, "="); ok {
			got := r.Org
			if k != "org" {
				got = r.Tags[k]
			}
			if !strings.EqualFold(got, v) {
				return false
			}
			continue
		}
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}

func (t *table) filter(words []string) []row {
	if len(words) == 0 {
		return t.rows
	}
	var out []row
	for _, r := range t.rows {
		if t.matches(r, words) {
			out = append(out, r)
		}
	}
	return out
}

func loadTable(cfgPath string) (*table, error) {
	cfg, err := config.Load(cfgPath)
	if errors.Is(err, config.ErrNotFound) {
		cfg, err = &config.Config{AWSConfigFile: config.ExpandHome("~/.aws/config")}, nil
	}
	if err != nil {
		return nil, err
	}
	content, err := awsconfig.ReadFile(cfg.AWSConfigFile)
	if err != nil {
		return nil, err
	}
	f, err := awsconfig.Parse(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.AWSConfigFile, err)
	}

	orgNames := cfg.OrgNames()
	names := map[string]map[string]string{} // org -> account ID -> name
	for _, n := range orgNames {
		o := cfg.Orgs[n]
		names[n] = sso.LoadInventory(o.Name, o.SSOStartURL).AccountNames()
		for id, a := range o.Accounts { // fall back to names saved by classify
			if names[n][id] == "" && a[config.NameKey] != "" {
				names[n][id] = a[config.NameKey]
			}
		}
	}

	t := &table{dims: cfg.DimensionNames()}
	for _, s := range f.Profiles() {
		r := row{Profile: s.Name, section: s, orgRank: len(orgNames) + 1, Tags: config.Tags{}}
		r.AccountID, r.Role = s.Keys["sso_account_id"], s.Keys["sso_role_name"]
		startURL := s.Keys["sso_start_url"]
		r.tokenKey = startURL
		if sess := s.Keys["sso_session"]; sess != "" {
			r.tokenKey, r.canRefresh = sess, true
			if ss := f.SSOSession(sess); ss != nil {
				startURL = ss.Keys["sso_start_url"]
			}
		}
		if startURL != "" {
			r.orgRank = len(orgNames) // SSO profile of an unconfigured org
			if o := cfg.OrgByStartURL(startURL); o != nil {
				r.Org = o.Name
				r.orgRank = indexOf(orgNames, o.Name)
				r.AccountName = names[o.Name][r.AccountID]
				r.Tags = o.Classify(r.AccountID, r.AccountName)
			}
		} else if arn := s.Keys["role_arn"]; arn != "" {
			r.Role = arn
		}
		t.rows = append(t.rows, r)
	}
	sort.SliceStable(t.rows, func(i, j int) bool {
		a, b := t.rows[i], t.rows[j]
		if a.orgRank != b.orgRank {
			return a.orgRank < b.orgRank
		}
		for _, d := range cfg.Dimensions {
			if x, y := d.Rank(a.Tags[d.Name]), d.Rank(b.Tags[d.Name]); x != y {
				return x < y
			}
			if a.Tags[d.Name] != b.Tags[d.Name] {
				return a.Tags[d.Name] < b.Tags[d.Name]
			}
		}
		if x, y := strings.ToLower(a.AccountName), strings.ToLower(b.AccountName); x != y {
			return x < y
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		if a.Role != b.Role {
			return a.Role < b.Role
		}
		return a.Profile < b.Profile
	})
	return t, nil
}

func cmdSelect(args []string) error {
	fs, cfgPath, shell := newFlags("awsp")
	unset := fs.Bool("u", false, "unset AWS_PROFILE")
	flat := fs.Bool("f", false, "flat fuzzy list instead of the step-by-step selector")
	words, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	if *unset {
		if *shell == "fish" {
			fmt.Println("set -e AWS_PROFILE")
		} else {
			fmt.Println("unset AWS_PROFILE")
		}
		cli.Logf("AWS_PROFILE unset")
		return nil
	}
	t, err := loadTable(*cfgPath)
	if err != nil {
		return err
	}
	rows := t.filter(words)
	var pick row
	switch len(rows) {
	case 0:
		return fmt.Errorf("no profiles match %q", strings.Join(words, " "))
	case 1:
		pick = rows[0]
	default:
		if *flat {
			pick, err = t.choose(rows)
		} else {
			recent := recentRows(rows, loadHistory().Recent, recentShow)
			pick, err = browse(t, rows, os.Getenv("AWS_PROFILE"), recent)
		}
		if err != nil {
			return err
		}
	}

	recordHistory(pick.Profile)
	desc := nonEmpty(pick.Org, pick.Tags.Display(t.dims), pick.AccountName, pick.AccountID, pick.Role)
	cli.Logf("AWS_PROFILE=%s  (%s)", pick.Profile, strings.Join(desc, " / "))
	if pick.tokenKey != "" && !sso.TokenUsable(pick.tokenKey, pick.canRefresh) {
		if pick.Org != "" {
			cli.Logf("warning: SSO sign-in for %s has expired; run: aws-sso-sync login %s", pick.Org, pick.Org)
		} else {
			cli.Logf("warning: SSO sign-in has expired; run: aws sso login --profile %s", pick.Profile)
		}
	}
	for _, v := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
		if os.Getenv(v) != "" {
			cli.Logf("warning: %s is set and takes precedence over AWS_PROFILE", v)
			break
		}
	}
	if term.IsTerminal(int(os.Stdout.Fd())) {
		cli.Logf("note: run through the shell function from `awsp shell-init` to change AWS_PROFILE in your shell.")
	}
	if *shell == "fish" {
		fmt.Printf("set -gx AWS_PROFILE '%s'\n", strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(pick.Profile))
	} else {
		fmt.Printf("export AWS_PROFILE='%s'\n", shellQuote(pick.Profile))
	}
	return nil
}

func (t *table) choose(rows []row) (row, error) {
	// Fixed-width columns sized to the data.
	header := t.header()
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
	}
	for _, r := range rows {
		for i, c := range t.columns(r) {
			widths[i] = max(widths[i], len(c))
		}
	}
	format := func(cols []string) string {
		var b strings.Builder
		for i, c := range cols {
			if i == len(cols)-1 {
				b.WriteString(c)
			} else {
				fmt.Fprintf(&b, "%-*s  ", widths[i], c)
			}
		}
		return b.String()
	}
	current := os.Getenv("AWS_PROFILE")
	idx, err := fuzzyfinder.Find(rows,
		func(i int) string {
			mark := "  "
			if rows[i].Profile == current {
				mark = "* "
			}
			return mark + format(t.columns(rows[i]))
		},
		fuzzyfinder.WithPromptString("aws> "),
		fuzzyfinder.WithHeader("  "+format(header)),
		fuzzyfinder.WithPreviewWindow(func(i, _, _ int) string {
			if i < 0 {
				return ""
			}
			s := rows[i].section
			lines := []string{awsconfig.ProfileHeader(s.Name)}
			keys := make([]string, 0, len(s.Keys))
			for k := range s.Keys {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				lines = append(lines, k+" = "+s.Keys[k])
			}
			if tags := rows[i].Tags.Display(t.dims); tags != "" {
				lines = append(lines, "", tags)
			}
			if s.Managed != "" {
				lines = append(lines, "", "(managed by aws-sso-sync: "+s.Managed+")")
			}
			return strings.Join(lines, "\n")
		}),
	)
	if errors.Is(err, fuzzyfinder.ErrAbort) {
		return row{}, errCancelled
	}
	if err != nil {
		return row{}, err
	}
	return rows[idx], nil
}

func cmdList(args []string) error {
	fs, cfgPath, _ := newFlags("list")
	words, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	t, err := loadTable(*cfgPath)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(t.header(), "\t"))
	for _, r := range t.filter(words) {
		fmt.Fprintln(tw, strings.Join(t.columns(r), "\t"))
	}
	return tw.Flush()
}

func cmdShellInit(args []string) error {
	fs := flag.NewFlagSet("shell-init", flag.ContinueOnError)
	name := fs.String("name", "awsp", "name of the shell function")
	pos, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	shell := filepath.Base(os.Getenv("SHELL"))
	if len(pos) > 0 {
		shell = pos[0]
	}
	exe, err := os.Executable()
	if err != nil {
		exe = "awsp"
	}
	exe = shellQuote(exe)
	// Subcommands that print to stdout run directly; everything else is eval'd.
	switch shell {
	case "fish":
		fmt.Printf(`function %[1]s
    switch "$argv[1]"
        case list shell-init help -h --help
            command '%[2]s' $argv
            return $status
    end
    set -l out (command '%[2]s' --shell fish $argv); or return $status
    eval (string join \n -- $out)
end
`, *name, exe)
	case "zsh", "bash", "sh":
		fmt.Printf(`%[1]s() {
  case "$1" in
    list|shell-init|help|-h|--help) command '%[2]s' "$@"; return $? ;;
  esac
  local out
  out="$(command '%[2]s' --shell %[3]s "$@")" || return $?
  eval "$out"
}
`, *name, exe, shell)
	default:
		return fmt.Errorf("unsupported shell %q (use zsh, bash or fish)", shell)
	}
	return nil
}

// shellQuote escapes a value for use inside single quotes.
func shellQuote(s string) string { return strings.ReplaceAll(s, "'", `'\''`) }

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func nonEmpty(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return len(list)
}
