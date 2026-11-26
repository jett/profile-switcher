// Package config loads the shared settings file used by aws-sso-sync and awsp.
//
// The file has three parts:
//
//   - dimensions: the ways accounts are classified (e.g. env, purpose), each
//     with an ordered list of values;
//   - orgs: one per client / IAM Identity Center portal;
//   - per org, accounts (account ID → one value per dimension) and optional
//     rules that classify accounts by name.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

// EnvConfigPath overrides the default config file location.
const EnvConfigPath = "PROFILE_SWITCHER_CONFIG"

const (
	defaultNameTemplate = "{{.AccountID}}_{{.RoleName}}"
	defaultAWSConfig    = "~/.aws/config"
	// NameKey is the reserved per-account key holding the account's name.
	NameKey = "name"
	// None is the value recording "deliberately no value" for a dimension.
	None = "-"
)

var (
	orgNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	dimNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// Config is the whole settings file.
type Config struct {
	// AWSConfigFile is the AWS shared config file profiles are written to and read from.
	AWSConfigFile string `yaml:"aws_config_file"`
	// Dimensions are the classification axes, in display/grouping order.
	Dimensions []*Dimension `yaml:"dimensions"`
	// Orgs maps an org (client) name to its settings.
	Orgs map[string]*Org `yaml:"orgs"`

	path string
}

// Dimension is one way of classifying accounts, e.g. env or purpose.
type Dimension struct {
	Name string `yaml:"name"`
	// Values are the known values in display order. Other values are allowed
	// and sort after these.
	Values []string `yaml:"values"`
}

// Org is one IAM Identity Center instance (one client / company).
type Org struct {
	SSOStartURL string `yaml:"sso_start_url"`
	SSORegion   string `yaml:"sso_region"`
	// SSOSessionName names the [sso-session] block; defaults to the org name.
	SSOSessionName string `yaml:"sso_session_name"`
	// DefaultRegion is written as `region` on generated profiles; defaults to SSORegion.
	DefaultRegion string `yaml:"default_region"`
	// Output is written as `output` on generated profiles (optional).
	Output string `yaml:"output"`
	// ProfileNameTemplate renders generated profile names.
	// Fields: .Org .AccountID .AccountName .RoleName .Email .Tags.<dimension>
	ProfileNameTemplate string `yaml:"profile_name_template"`
	// Rules classify accounts by name; checked in order, earlier rules win.
	// Values set explicitly under Accounts always win over rules.
	Rules []*Rule `yaml:"rules"`
	// Accounts maps account ID to {name: ..., <dimension>: <value>, ...}.
	Accounts map[string]map[string]string `yaml:"accounts"`

	Name     string `yaml:"-"`
	dims     []*Dimension
	nameTmpl *template.Template
}

// Rule sets dimension values for accounts whose name matches a regexp.
type Rule struct {
	AccountNameMatch string            `yaml:"account_name_match"`
	Set              map[string]string `yaml:"set"`

	re *regexp.Regexp
}

// Tags holds one value per dimension ("" = not classified, None = no value).
type Tags map[string]string

// DefaultPath returns the config path honoring $PROFILE_SWITCHER_CONFIG and
// $XDG_CONFIG_HOME, falling back to ~/.config/profile-switcher/config.yaml.
func DefaultPath() string {
	if p := os.Getenv(EnvConfigPath); p != "" {
		return ExpandHome(p)
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "profile-switcher", "config.yaml")
}

// ErrNotFound is returned by Load when the config file does not exist.
var ErrNotFound = errors.New("config file not found")

// Load reads, defaults and validates the config at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s (create it with `aws-sso-sync add-org`)", ErrNotFound, path)
	}
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.path = path
	return c, nil
}

// Parse decodes and validates config file contents.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := c.finalize(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Path is the file the config was loaded from.
func (c *Config) Path() string { return c.path }

func (c *Config) finalize() error {
	if c.AWSConfigFile == "" {
		c.AWSConfigFile = defaultAWSConfig
	}
	c.AWSConfigFile = ExpandHome(c.AWSConfigFile)
	seen := map[string]bool{}
	for i, d := range c.Dimensions {
		if d == nil || !dimNameRE.MatchString(d.Name) {
			return fmt.Errorf("dimensions[%d]: name must match %s", i, dimNameRE)
		}
		if d.Name == NameKey {
			return fmt.Errorf("dimensions[%d]: %q is reserved", i, NameKey)
		}
		if seen[d.Name] {
			return fmt.Errorf("dimensions: duplicate name %q", d.Name)
		}
		seen[d.Name] = true
	}
	for name, o := range c.Orgs {
		if o == nil {
			return fmt.Errorf("orgs.%s: empty org", name)
		}
		o.Name = name
		o.dims = c.Dimensions
		if err := o.finalize(seen); err != nil {
			return fmt.Errorf("orgs.%s: %w", name, err)
		}
	}
	return nil
}

func (o *Org) finalize(dims map[string]bool) error {
	if !orgNameRE.MatchString(o.Name) {
		return errors.New("org name may only contain letters, digits, '.', '_' and '-'")
	}
	o.SSOStartURL = NormalizeStartURL(o.SSOStartURL)
	if o.SSOStartURL == "" {
		return errors.New("sso_start_url is required")
	}
	if o.SSORegion == "" {
		return errors.New("sso_region is required")
	}
	if o.SSOSessionName == "" {
		o.SSOSessionName = o.Name
	}
	if !orgNameRE.MatchString(o.SSOSessionName) {
		return errors.New("sso_session_name may only contain letters, digits, '.', '_' and '-'")
	}
	if o.DefaultRegion == "" {
		o.DefaultRegion = o.SSORegion
	}
	if o.ProfileNameTemplate == "" {
		o.ProfileNameTemplate = defaultNameTemplate
	}
	t, err := template.New("profile").Option("missingkey=error").Parse(o.ProfileNameTemplate)
	if err != nil {
		return fmt.Errorf("profile_name_template: %w", err)
	}
	o.nameTmpl = t
	for i, r := range o.Rules {
		if r == nil || r.AccountNameMatch == "" {
			return fmt.Errorf("rules[%d]: account_name_match is required", i)
		}
		if r.re, err = regexp.Compile(r.AccountNameMatch); err != nil {
			return fmt.Errorf("rules[%d].account_name_match: %w", i, err)
		}
		for k := range r.Set {
			if !dims[k] {
				return fmt.Errorf("rules[%d].set: unknown dimension %q", i, k)
			}
		}
	}
	for id, a := range o.Accounts {
		for k := range a {
			if k != NameKey && !dims[k] {
				return fmt.Errorf("accounts.%s: unknown dimension %q (defined: %s)", id, k, strings.Join(dimNames(o.dims), ", "))
			}
		}
	}
	return nil
}

// OrgNames returns org names sorted alphabetically.
func (c *Config) OrgNames() []string {
	names := make([]string, 0, len(c.Orgs))
	for n := range c.Orgs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// SelectOrgs returns the named orgs, or all orgs when names is empty.
func (c *Config) SelectOrgs(names []string) ([]*Org, error) {
	if len(c.Orgs) == 0 {
		return nil, fmt.Errorf("no orgs configured in %s (add one with `aws-sso-sync add-org`)", c.path)
	}
	if len(names) == 0 {
		names = c.OrgNames()
	}
	out := make([]*Org, 0, len(names))
	for _, n := range names {
		o, ok := c.Orgs[n]
		if !ok {
			return nil, fmt.Errorf("unknown org %q (configured: %s)", n, strings.Join(c.OrgNames(), ", "))
		}
		out = append(out, o)
	}
	return out, nil
}

// OrgByStartURL finds the org for an SSO start URL.
func (c *Config) OrgByStartURL(url string) *Org {
	url = NormalizeStartURL(url)
	for _, o := range c.Orgs {
		if o.SSOStartURL == url {
			return o
		}
	}
	return nil
}

// DimensionNames returns the dimension names in order.
func (c *Config) DimensionNames() []string { return dimNames(c.Dimensions) }

// Dimension returns the named dimension, or nil.
func (c *Config) Dimension(name string) *Dimension {
	for _, d := range c.Dimensions {
		if d.Name == name {
			return d
		}
	}
	return nil
}

func dimNames(dims []*Dimension) []string {
	out := make([]string, len(dims))
	for i, d := range dims {
		out[i] = d.Name
	}
	return out
}

// Rank orders a dimension's values as configured; unknown values come next,
// then None, then unclassified ("").
func (d *Dimension) Rank(v string) int {
	switch v {
	case "":
		return len(d.Values) + 2
	case None:
		return len(d.Values) + 1
	}
	if i := slices.Index(d.Values, v); i >= 0 {
		return i
	}
	return len(d.Values)
}

// Classify returns the account's value for every dimension: explicit values
// under accounts first, then the first matching rule. A dimension with no
// decision maps to "".
func (o *Org) Classify(accountID, accountName string) Tags {
	tags := Tags{}
	explicit := o.Accounts[accountID]
	for _, d := range o.dims {
		if v, ok := explicit[d.Name]; ok {
			if v == "" {
				v = None
			}
			tags[d.Name] = v
			continue
		}
		tags[d.Name] = ""
		for _, r := range o.Rules {
			if v, ok := r.Set[d.Name]; ok && accountName != "" && r.re.MatchString(accountName) {
				tags[d.Name] = v
				break
			}
		}
	}
	return tags
}

// Explicit reports whether the account has an explicit value for dim.
func (o *Org) Explicit(accountID, dim string) bool {
	_, ok := o.Accounts[accountID][dim]
	return ok
}

// Unclassified returns the dimensions with no decision, in order.
func (t Tags) Unclassified(dims []string) []string {
	var out []string
	for _, d := range dims {
		if t[d] == "" {
			out = append(out, d)
		}
	}
	return out
}

// Display returns "env=prod purpose=data", skipping empty values.
func (t Tags) Display(dims []string) string {
	var parts []string
	for _, d := range dims {
		if v := t[d]; v != "" && v != None {
			parts = append(parts, d+"="+v)
		}
	}
	return strings.Join(parts, " ")
}

// NameData is the data available to profile_name_template.
type NameData struct {
	Org, AccountID, AccountName, RoleName, Email string
	// Tags holds every dimension; unset or None values are "".
	Tags map[string]string
}

// ProfileName renders and sanitizes the profile name for an account/role.
func (o *Org) ProfileName(d NameData, tags Tags) (string, error) {
	d.Org = o.Name
	d.Tags = map[string]string{}
	for _, dim := range o.dims {
		if v := tags[dim.Name]; v != None {
			d.Tags[dim.Name] = v
		} else {
			d.Tags[dim.Name] = ""
		}
	}
	var b strings.Builder
	if err := o.nameTmpl.Execute(&b, d); err != nil {
		return "", fmt.Errorf("orgs.%s.profile_name_template: %w", o.Name, err)
	}
	name := SanitizeProfileName(b.String())
	if name == "" {
		return "", fmt.Errorf("orgs.%s.profile_name_template produced an empty name for %s/%s", o.Name, d.AccountID, d.RoleName)
	}
	return name, nil
}

// SanitizeProfileName keeps [A-Za-z0-9._-] and collapses everything else to
// "-". Empty template segments (e.g. a blank tag) collapse cleanly.
func SanitizeProfileName(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.TrimSpace(s) {
		ok := r == '.' || r == '_' || r == '-' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if ok {
			b.WriteRune(r)
			dash = r == '-'
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-._")
	for _, dup := range []string{"..", "__", "--"} {
		for strings.Contains(out, dup) {
			out = strings.ReplaceAll(out, dup, dup[:1])
		}
	}
	return out
}

// NormalizeStartURL trims whitespace, a trailing "#/" and "/".
func NormalizeStartURL(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimSuffix(u, "#/")
	return strings.TrimRight(u, "/")
}

// ExpandHome expands a leading "~/" to the user's home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
