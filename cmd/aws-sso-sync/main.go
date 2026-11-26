// Command aws-sso-sync fetches the accounts and roles available in each
// configured IAM Identity Center org and writes matching profiles into a
// marked section of the AWS config file.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"profile-switcher/internal/awsconfig"
	"profile-switcher/internal/cli"
	"profile-switcher/internal/config"
	"profile-switcher/internal/sso"
)

const usage = `aws-sso-sync - write AWS profiles for every account/role in your SSO orgs

Usage:
  aws-sso-sync [sync] [org...] [--apply] [-v]   show (or with --apply, write) profile changes
  aws-sso-sync classify [org...] [--dimension d1,d2] [--all] [--refresh]
                                               classify accounts interactively (env, purpose, ...)
  aws-sso-sync add-dimension NAME [--values a,b,c]
                                               add a classification dimension, or values to one
  aws-sso-sync clean [org...] [--apply]        remove aws-sso-sync sections from the AWS config file
  aws-sso-sync list [org...] [--refresh] [--json]
  aws-sso-sync login [org...]                  sign in to SSO again
  aws-sso-sync add-org [--name N] [--start-url URL] [--sso-region R] [--region R]

With no org arguments, commands apply to every org in the config.
All commands accept --config PATH (default: $PROFILE_SWITCHER_CONFIG or
~/.config/profile-switcher/config.yaml).

Profiles are written only between these lines in the AWS config file:
  # BEGIN aws-sso-sync: <org>
  # END aws-sso-sync: <org>
Profiles you already have outside those lines are never changed.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, cli.ErrInterrupted) || errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "aws-sso-sync: interrupted")
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "aws-sso-sync:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	cmd := "sync"
	if len(args) > 0 {
		switch args[0] {
		case "sync", "classify", "add-dimension", "clean", "list", "login", "add-org":
			cmd, args = args[0], args[1:]
		case "help", "-h", "--help":
			fmt.Print(usage)
			return nil
		}
	}
	switch cmd {
	case "classify":
		return cmdClassify(ctx, args)
	case "add-dimension":
		return cmdAddDimension(args)
	case "clean":
		return cmdClean(args)
	case "list":
		return cmdList(ctx, args)
	case "login":
		return cmdLogin(ctx, args)
	case "add-org":
		return cmdAddOrg(ctx, args)
	default:
		return cmdSync(ctx, args)
	}
}

func newFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	return fs, fs.String("config", config.DefaultPath(), "path to config file")
}

func loadOrgs(cfgPath string, names []string) (*config.Config, []*config.Org, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, nil, err
	}
	orgs, err := cfg.SelectOrgs(names)
	return cfg, orgs, err
}

// ---------------------------------------------------------------- sync

func cmdSync(ctx context.Context, args []string) error {
	fs, cfgPath := newFlags("sync")
	apply := fs.Bool("apply", false, "write the changes (default is a dry run)")
	verbose := fs.Bool("v", false, "list unchanged and skipped profiles too")
	names, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	cfg, orgs, err := loadOrgs(*cfgPath, names)
	if err != nil {
		return err
	}
	content, err := awsconfig.ReadFile(cfg.AWSConfigFile)
	if err != nil {
		return err
	}
	original := content

	for _, org := range orgs {
		inv, err := sso.New(org).Fetch(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", org.Name, err)
		}
		parsed, err := awsconfig.Parse(content)
		if err != nil {
			return fmt.Errorf("%s: %w", cfg.AWSConfigFile, err)
		}
		plan, err := planSection(cfg, org, inv, parsed)
		if err != nil {
			return err
		}
		plan.print(org, *verbose)
		if content, err = awsconfig.ReplaceManaged(content, org.Name, plan.body); err != nil {
			return fmt.Errorf("%s: %w", cfg.AWSConfigFile, err)
		}
	}

	switch {
	case content == original:
		cli.Logf("\n%s is up to date.", cfg.AWSConfigFile)
	case !*apply:
		cli.Logf("\nDry run: nothing written. Re-run with --apply to update %s.", cfg.AWSConfigFile)
	default:
		if err := awsconfig.WriteFile(cfg.AWSConfigFile, content); err != nil {
			return err
		}
		cli.Logf("\nUpdated %s (backup: %s.aws-sso-sync.bak).", cfg.AWSConfigFile, cfg.AWSConfigFile)
	}
	return nil
}

type syncPlan struct {
	body                       []string
	accounts, roles            int
	added, removed, unchanged  []string
	skipped                    []string // names already defined outside our section
	unclassified               int      // accounts missing a value for some dimension
	sessionOutside, sessionBad bool
}

type entry struct {
	role    sso.Role
	tags    config.Tags
	profile string
}

// compareTags orders by each dimension's configured value order.
func compareTags(cfg *config.Config, a, b config.Tags) int {
	for _, d := range cfg.Dimensions {
		if x, y := d.Rank(a[d.Name]), d.Rank(b[d.Name]); x != y {
			return x - y
		}
		if a[d.Name] != b[d.Name] {
			return strings.Compare(a[d.Name], b[d.Name])
		}
	}
	return 0
}

func groupLabel(d *config.Dimension, v string) string {
	switch v {
	case "":
		return d.Name + ": unclassified"
	case config.None:
		return d.Name + ": none"
	}
	return d.Name + ": " + v
}

func planSection(cfg *config.Config, org *config.Org, inv *sso.Inventory, f *awsconfig.File) (*syncPlan, error) {
	p := &syncPlan{roles: len(inv.Roles)}
	dims := cfg.DimensionNames()
	outside := map[string]bool{}
	oldManaged := map[string]bool{}
	for _, s := range f.Profiles() {
		if s.Managed == org.Name {
			oldManaged[s.Name] = true
		} else {
			outside[s.Name] = true
		}
	}

	var entries []entry
	seenAcct := map[string]bool{}
	seenName := map[string]bool{}
	for _, r := range inv.Roles {
		tags := org.Classify(r.AccountID, r.AccountName)
		if !seenAcct[r.AccountID] {
			seenAcct[r.AccountID] = true
			p.accounts++
			if len(tags.Unclassified(dims)) > 0 {
				p.unclassified++
			}
		}
		name, err := org.ProfileName(config.NameData{AccountID: r.AccountID, AccountName: r.AccountName, RoleName: r.RoleName, Email: r.Email}, tags)
		if err != nil {
			return nil, err
		}
		if seenName[name] {
			return nil, fmt.Errorf("orgs.%s.profile_name_template produces %q for more than one role; include .AccountID and .RoleName", org.Name, name)
		}
		seenName[name] = true
		if outside[name] {
			p.skipped = append(p.skipped, name)
			continue
		}
		entries = append(entries, entry{r, tags, name})
	}
	// Inventory order is account name; group by dimensions on top of that.
	sort.SliceStable(entries, func(i, j int) bool { return compareTags(cfg, entries[i].tags, entries[j].tags) < 0 })

	body := []string{
		fmt.Sprintf("# Managed by aws-sso-sync for org %q (%s).", org.Name, org.SSOStartURL),
		"# Edits between these markers are overwritten. Remove with: aws-sso-sync clean " + org.Name,
	}
	if s := f.SSOSession(org.SSOSessionName); s != nil && s.Managed != org.Name {
		p.sessionOutside = true
		p.sessionBad = config.NormalizeStartURL(s.Keys["sso_start_url"]) != org.SSOStartURL
	} else {
		body = append(body,
			awsconfig.SSOSessionHeader(org.SSOSessionName),
			"sso_start_url = "+org.SSOStartURL,
			"sso_region = "+org.SSORegion,
			"sso_registration_scopes = sso:account:access",
		)
	}
	// Section headers follow the first (primary) dimension.
	var primary *config.Dimension
	if len(cfg.Dimensions) > 0 {
		primary = cfg.Dimensions[0]
	}
	lastGroup := "\x00"
	for _, e := range entries {
		if primary != nil {
			if g := e.tags[primary.Name]; g != lastGroup {
				lastGroup = g
				body = append(body, "", "# ===== "+groupLabel(primary, g)+" =====")
			}
		}
		comment := fmt.Sprintf("# %s (%s)", e.role.AccountName, e.role.AccountID)
		if t := e.tags.Display(dims); t != "" {
			comment += "  " + t
		}
		body = append(body,
			"",
			comment,
			awsconfig.ProfileHeader(e.profile),
			"sso_session = "+org.SSOSessionName,
			"sso_account_id = "+e.role.AccountID,
			"sso_role_name = "+e.role.RoleName,
			"region = "+org.DefaultRegion,
		)
		if org.Output != "" {
			body = append(body, "output = "+org.Output)
		}
		if oldManaged[e.profile] {
			p.unchanged = append(p.unchanged, e.profile)
			delete(oldManaged, e.profile)
		} else {
			p.added = append(p.added, e.profile)
		}
	}
	for name := range oldManaged {
		p.removed = append(p.removed, name)
	}
	sort.Strings(p.removed)
	p.body = body
	return p, nil
}

func (p *syncPlan) print(org *config.Org, verbose bool) {
	cli.Logf("\n%s: %d roles in %d accounts", org.Name, p.roles, p.accounts)
	for _, n := range p.added {
		cli.Logf("  + %s", n)
	}
	for _, n := range p.removed {
		cli.Logf("  - %s", n)
	}
	if verbose {
		for _, n := range p.unchanged {
			cli.Logf("  = %s", n)
		}
		for _, n := range p.skipped {
			cli.Logf("  ~ %s (already defined outside the aws-sso-sync section)", n)
		}
	} else {
		if len(p.unchanged) > 0 {
			cli.Logf("  = %d unchanged", len(p.unchanged))
		}
		if len(p.skipped) > 0 {
			cli.Logf("  ~ %d skipped: already defined outside the aws-sso-sync section (-v to list)", len(p.skipped))
		}
	}
	if p.sessionOutside {
		cli.Logf("  ~ [sso-session %s] already defined outside the aws-sso-sync section; using it", org.SSOSessionName)
		if p.sessionBad {
			cli.Logf("  ! warning: that sso-session's sso_start_url is not %s", org.SSOStartURL)
		}
	}
	if p.unclassified > 0 {
		cli.Logf("  ! %d account(s) are not fully classified; run: aws-sso-sync classify %s", p.unclassified, org.Name)
	}
}

// ---------------------------------------------------------------- classify

func cmdClassify(ctx context.Context, args []string) error {
	fs, cfgPath := newFlags("classify")
	all := fs.Bool("all", false, "ask about every account, including already classified ones")
	dimFlag := fs.String("dimension", "", "only these dimensions (comma-separated); default all")
	refresh := fs.Bool("refresh", false, "fetch the account list from SSO instead of the last sync")
	names, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	in := cli.NewPrompter(ctx)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if len(cfg.Dimensions) == 0 {
		cli.Logf("No classification dimensions are defined yet.")
		name, err := in.Require("Dimension name (e.g. env)")
		if err != nil {
			return err
		}
		vals, err := in.Ask("Values, comma-separated in display order (e.g. sandbox,dev,test,staging,prod): ")
		if errors.Is(err, cli.ErrInterrupted) {
			return err
		}
		if err := config.AddDimension(*cfgPath, name, splitList(vals)); err != nil {
			return err
		}
		cli.Logf("Add more later with: aws-sso-sync add-dimension NAME --values a,b,c")
		if cfg, err = config.Load(*cfgPath); err != nil {
			return err
		}
	}
	var dims []*config.Dimension
	if *dimFlag == "" {
		dims = cfg.Dimensions
	} else {
		for _, n := range splitList(*dimFlag) {
			d := cfg.Dimension(n)
			if d == nil {
				return fmt.Errorf("unknown dimension %q (defined: %s)", n, strings.Join(cfg.DimensionNames(), ", "))
			}
			dims = append(dims, d)
		}
	}
	orgs, err := cfg.SelectOrgs(names)
	if err != nil {
		return err
	}
	c := &classifier{cfgPath: *cfgPath, cfg: cfg, dims: dims, all: *all, in: in}
	for _, org := range orgs {
		inv, err := inventory(ctx, org, *refresh)
		if err != nil {
			return err
		}
		if quit, err := c.org(org, inv); err != nil || quit {
			return err
		}
	}
	cli.Logf("\nDone. Run `aws-sso-sync --apply` to regroup the profiles in your AWS config file.")
	return nil
}

type classifier struct {
	cfgPath string
	cfg     *config.Config
	dims    []*config.Dimension
	all     bool
	in      *cli.Prompter
}

func (c *classifier) org(org *config.Org, inv *sso.Inventory) (quit bool, err error) {
	type account struct {
		id, name string
		roles    []string
		ask      []*config.Dimension
		tags     config.Tags
	}
	var todo []*account
	byID := map[string]*account{}
	for _, r := range inv.Roles {
		if a := byID[r.AccountID]; a != nil {
			a.roles = append(a.roles, r.RoleName)
			continue
		}
		a := &account{id: r.AccountID, name: r.AccountName, roles: []string{r.RoleName}, tags: org.Classify(r.AccountID, r.AccountName)}
		byID[r.AccountID] = a
		for _, d := range c.dims {
			if c.all || a.tags[d.Name] == "" {
				a.ask = append(a.ask, d)
			}
		}
		if len(a.ask) > 0 {
			todo = append(todo, a)
		}
	}
	if len(todo) == 0 {
		cli.Logf("%s: every account is classified (use --all to change them).", org.Name)
		return false, nil
	}

	cli.Logf("\nClassifying %d account(s) in %s. Answers are saved to %s after each account.", len(todo), org.Name, c.cfgPath)
	cli.Logf("Enter a number or value, n = none, Enter/s = skip, +name = new value, q = quit.")
	for i, a := range todo {
		cli.Logf("\n[%d/%d] %s  %s\n       roles: %s", i+1, len(todo), a.name, a.id, strings.Join(a.roles, ", "))
		answers := map[string]string{}
		for _, d := range a.ask {
			v, quit, err := c.ask(d, a.tags[d.Name])
			if err != nil {
				// Keep what was answered for this account before Ctrl-C.
				if serr := c.save(org, a.id, a.name, answers); serr != nil {
					return false, serr
				}
				return false, err
			}
			if quit {
				return true, c.save(org, a.id, a.name, answers)
			}
			if v != "" {
				answers[d.Name] = v
			}
		}
		if err := c.save(org, a.id, a.name, answers); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (c *classifier) save(org *config.Org, id, name string, answers map[string]string) error {
	if len(answers) == 0 {
		return nil
	}
	return config.SetAccount(c.cfgPath, org.Name, id, name, answers, c.cfg.DimensionNames())
}

// ask prompts for one dimension. It returns "" to skip.
func (c *classifier) ask(d *config.Dimension, current string) (value string, quit bool, err error) {
	var opts []string
	for j, v := range d.Values {
		opts = append(opts, fmt.Sprintf("%d) %s", j+1, v))
	}
	cur := ""
	if current != "" {
		cur = " [" + current + "]"
	}
	cli.Logf("       %s%s: %s", d.Name, cur, strings.Join(opts, "  "))
	for {
		ans, err := c.in.Ask("       > ")
		if errors.Is(err, cli.ErrInterrupted) {
			return "", false, err
		}
		if err != nil {
			return "", true, nil
		}
		switch {
		case ans == "q":
			return "", true, nil
		case ans == "" || ans == "s":
			return "", false, nil
		case ans == "n":
			return config.None, false, nil
		case strings.HasPrefix(ans, "+"):
			v := config.SanitizeProfileName(ans[1:])
			if v == "" || v == config.None {
				cli.Logf("       invalid value")
				continue
			}
			if !slices.Contains(d.Values, v) {
				if err := config.AddDimension(c.cfgPath, d.Name, []string{v}); err != nil {
					return "", false, err
				}
				d.Values = append(d.Values, v)
			}
			return v, false, nil
		}
		if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(d.Values) {
			return d.Values[n-1], false, nil
		}
		if slices.Contains(d.Values, ans) {
			return ans, false, nil
		}
		cli.Logf("       enter 1-%d, a listed value, n, s, q or +name", len(d.Values))
	}
}

// ---------------------------------------------------------------- add-dimension

func cmdAddDimension(args []string) error {
	fs, cfgPath := newFlags("add-dimension")
	values := fs.String("values", "", "comma-separated values in display order")
	pos, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: aws-sso-sync add-dimension NAME [--values a,b,c]")
	}
	if err := config.AddDimension(*cfgPath, pos[0], splitList(*values)); err != nil {
		return err
	}
	cli.Logf("Dimension %q updated in %s.\nNext: aws-sso-sync classify --dimension %s", pos[0], *cfgPath, pos[0])
	return nil
}

// ---------------------------------------------------------------- clean

func cmdClean(args []string) error {
	fs, cfgPath := newFlags("clean")
	apply := fs.Bool("apply", false, "remove the sections (default is a dry run)")
	names, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	// Cleaning should work even for orgs no longer in the config, or with no config.
	awsPath := config.ExpandHome("~/.aws/config")
	if cfg, err := config.Load(*cfgPath); err == nil {
		awsPath = cfg.AWSConfigFile
	} else if !errors.Is(err, config.ErrNotFound) {
		return err
	}
	content, err := awsconfig.ReadFile(awsPath)
	if err != nil {
		return err
	}
	parsed, err := awsconfig.Parse(content)
	if err != nil {
		return fmt.Errorf("%s: %w", awsPath, err)
	}
	if len(names) == 0 {
		names = parsed.ManagedOrgs
	}
	if len(names) == 0 {
		cli.Logf("No aws-sso-sync sections in %s.", awsPath)
		return nil
	}
	removed := 0
	for _, org := range names {
		n := 0
		for _, s := range parsed.Profiles() {
			if s.Managed == org {
				n++
			}
		}
		var found bool
		if content, found, err = awsconfig.RemoveManaged(content, org); err != nil {
			return fmt.Errorf("%s: %w", awsPath, err)
		}
		if !found {
			cli.Logf("%s: no aws-sso-sync section", org)
			continue
		}
		removed++
		cli.Logf("%s: remove section with %d profile(s)", org, n)
	}
	switch {
	case removed == 0:
	case !*apply:
		cli.Logf("\nDry run: nothing written. Re-run with --apply to update %s.", awsPath)
	default:
		if err := awsconfig.WriteFile(awsPath, content); err != nil {
			return err
		}
		cli.Logf("\nUpdated %s (backup: %s.aws-sso-sync.bak).", awsPath, awsPath)
	}
	return nil
}

// ---------------------------------------------------------------- list

func cmdList(ctx context.Context, args []string) error {
	fs, cfgPath := newFlags("list")
	refresh := fs.Bool("refresh", false, "fetch from SSO instead of using the last sync")
	asJSON := fs.Bool("json", false, "print JSON")
	names, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	cfg, orgs, err := loadOrgs(*cfgPath, names)
	if err != nil {
		return err
	}
	type row struct {
		Org     string      `json:"org"`
		Tags    config.Tags `json:"tags"`
		Profile string      `json:"profile"`
		sso.Role
	}
	var rows []row
	for _, org := range orgs {
		inv, err := inventory(ctx, org, *refresh)
		if err != nil {
			return err
		}
		start := len(rows)
		for _, r := range inv.Roles {
			tags := org.Classify(r.AccountID, r.AccountName)
			name, err := org.ProfileName(config.NameData{AccountID: r.AccountID, AccountName: r.AccountName, RoleName: r.RoleName, Email: r.Email}, tags)
			if err != nil {
				return err
			}
			rows = append(rows, row{org.Name, tags, name, r})
		}
		part := rows[start:]
		sort.SliceStable(part, func(i, j int) bool { return compareTags(cfg, part[i].Tags, part[j].Tags) < 0 })
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	dims := cfg.DimensionNames()
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	header := append([]string{"ORG"}, upper(dims)...)
	fmt.Fprintln(tw, strings.Join(append(header, "ACCOUNT", "ID", "ROLE", "PROFILE"), "\t"))
	for _, r := range rows {
		cols := []string{r.Org}
		for _, d := range dims {
			cols = append(cols, tagCell(r.Tags[d]))
		}
		cols = append(cols, r.AccountName, r.AccountID, r.RoleName, r.Profile)
		fmt.Fprintln(tw, strings.Join(cols, "\t"))
	}
	return tw.Flush()
}

func inventory(ctx context.Context, org *config.Org, refresh bool) (*sso.Inventory, error) {
	if !refresh {
		if inv := sso.LoadInventory(org.Name, org.SSOStartURL); inv != nil {
			return inv, nil
		}
	}
	inv, err := sso.New(org).Fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", org.Name, err)
	}
	return inv, nil
}

// ---------------------------------------------------------------- login

func cmdLogin(ctx context.Context, args []string) error {
	fs, cfgPath := newFlags("login")
	names, err := cli.Parse(fs, args)
	if err != nil {
		return err
	}
	_, orgs, err := loadOrgs(*cfgPath, names)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if _, err := sso.New(org).AccessToken(ctx, true); err != nil {
			return fmt.Errorf("%s: %w", org.Name, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------- add-org

func cmdAddOrg(ctx context.Context, args []string) error {
	fs, cfgPath := newFlags("add-org")
	name := fs.String("name", "", "org name (e.g. the client's name)")
	startURL := fs.String("start-url", "", "IAM Identity Center start URL")
	ssoRegion := fs.String("sso-region", "", "IAM Identity Center region")
	region := fs.String("region", "", "region for generated profiles (default: sso-region)")
	if _, err := cli.Parse(fs, args); err != nil {
		return err
	}
	in := cli.NewPrompter(ctx)
	var err error
	for _, q := range []struct {
		v     *string
		label string
	}{
		{name, "Org name (e.g. acme)"},
		{startURL, "SSO start URL (e.g. https://my-org.awsapps.com/start)"},
		{ssoRegion, "SSO region (e.g. us-east-1)"},
	} {
		if strings.TrimSpace(*q.v) == "" {
			if *q.v, err = in.Require(q.label); err != nil {
				return err
			}
		}
	}
	if err := config.AddOrg(*cfgPath, config.NewOrg{
		Name: *name, StartURL: *startURL, SSORegion: *ssoRegion, DefaultRegion: *region,
	}); err != nil {
		return err
	}
	cli.Logf("Added org %q to %s.\nNext: aws-sso-sync classify %s   (classify accounts)\n      aws-sso-sync %s --apply", *name, *cfgPath, *name, *name)
	return nil
}

// ---------------------------------------------------------------- helpers

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = config.SanitizeProfileName(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func upper(list []string) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = strings.ToUpper(s)
	}
	return out
}

// tagCell shows "?" for unclassified and "-" for none.
func tagCell(v string) string {
	if v == "" {
		return "?"
	}
	return v
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
