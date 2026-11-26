package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleConfig = `# my comment survives edits
aws_config_file: ~/.aws/config
dimensions:
  - name: env
    values: [sandbox, dev, staging, prod]
  - name: purpose
    values: [data, network, workload]
orgs:
  acme:
    sso_start_url: https://acme.awsapps.com/start/#/
    sso_region: us-west-2
    rules:
      - account_name_match: "(?i)staging"
        set: {env: staging}
      - account_name_match: "(?i)data"
        set: {purpose: data}
    accounts:
      "012345678901": {name: Prod Network, env: prod, purpose: network}
      "999": {name: Odd, env: "-"}
      "555": {name: Staging Data, env: dev}
`

func TestSanitizeProfileName(t *testing.T) {
	cases := map[string]string{
		"Prod Account.Admin": "Prod-Account.Admin",
		"  a  b  ":           "a-b",
		"x/y:z":              "x-y-z",
		"042_Admin":          "042_Admin",
		"acme..Admin":        "acme.Admin", // empty tag segment
		".lead.":             "lead",
	}
	for in, want := range cases {
		if got := SanitizeProfileName(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestClassify(t *testing.T) {
	c, err := Parse([]byte(sampleConfig))
	if err != nil {
		t.Fatal(err)
	}
	o := c.Orgs["acme"]
	if o.SSOStartURL != "https://acme.awsapps.com/start" || o.SSOSessionName != "acme" || o.DefaultRegion != "us-west-2" {
		t.Errorf("defaults wrong: %+v", o)
	}
	dims := c.DimensionNames()
	for _, tc := range []struct {
		id, name, want string
		unclassified   []string
	}{
		{"012345678901", "x", "env=prod purpose=network", nil},
		{"999", "Odd", "", []string{"purpose"}},                   // env explicitly none
		{"555", "Staging Data", "env=dev purpose=data", nil},      // explicit beats rule
		{"1", "Core Staging", "env=staging", []string{"purpose"}}, // rule
		{"2", "Mystery", "", []string{"env", "purpose"}},
	} {
		tags := o.Classify(tc.id, tc.name)
		if got := tags.Display(dims); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.id, got, tc.want)
		}
		if got := strings.Join(tags.Unclassified(dims), ","); got != strings.Join(tc.unclassified, ",") {
			t.Errorf("%s: unclassified %q want %v", tc.id, got, tc.unclassified)
		}
	}
	if tags := o.Classify("999", ""); tags["env"] != None {
		t.Errorf("explicit none: %q", tags["env"])
	}
	env := c.Dimension("env")
	if !(env.Rank("sandbox") < env.Rank("prod") && env.Rank("prod") < env.Rank("other") && env.Rank("other") < env.Rank(None) && env.Rank(None) < env.Rank("")) {
		t.Error("rank order")
	}
}

func TestProfileNameTemplate(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(sampleConfig, "    sso_region: us-west-2\n",
		"    sso_region: us-west-2\n    profile_name_template: \"{{.Org}}.{{.Tags.env}}.{{.AccountName}}.{{.RoleName}}\"\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	o := c.Orgs["acme"]
	name, err := o.ProfileName(NameData{AccountID: "999", AccountName: "Odd", RoleName: "Admin"}, o.Classify("999", "Odd"))
	if err != nil || name != "acme.Odd.Admin" {
		t.Errorf("name=%q err=%v", name, err)
	}
	name, _ = o.ProfileName(NameData{AccountID: "012345678901", AccountName: "Prod Network", RoleName: "Admin"}, o.Classify("012345678901", ""))
	if name != "acme.prod.Prod-Network.Admin" {
		t.Errorf("name=%q", name)
	}
}

func TestValidation(t *testing.T) {
	bad := map[string]string{
		"unknown key":          "orgs:\n  a:\n    sso_start_url: x\n    sso_region: y\n    bogus: 1\n",
		"unknown dim on acct":  "orgs:\n  a:\n    sso_start_url: x\n    sso_region: y\n    accounts:\n      \"1\": {colour: red}\n",
		"unknown dim on rule":  "orgs:\n  a:\n    sso_start_url: x\n    sso_region: y\n    rules:\n      - account_name_match: x\n        set: {colour: red}\n",
		"reserved dim name":    "dimensions:\n  - name: name\n",
		"bad dim name":         "dimensions:\n  - name: Env\n",
		"duplicate dimensions": "dimensions:\n  - name: env\n  - name: env\n",
	}
	for name, cfg := range bad {
		if _, err := Parse([]byte(cfg)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestEdits(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(sampleConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dims := []string{"env", "purpose", "owner"}
	must(AddDimension(p, "owner", []string{"platform", "data-team"}))
	must(AddDimension(p, "purpose", []string{"security", "data"})) // only security is new
	must(SetAccount(p, "acme", "012345678901", "Prod Network", map[string]string{"owner": "platform"}, dims))
	must(SetAccount(p, "acme", "123", "New Acct", map[string]string{"purpose": "security", "env": None}, dims))
	must(SetAccount(p, "acme", "555", "Staging Data", map[string]string{"env": ""}, dims)) // clear
	must(AddOrg(p, NewOrg{Name: "globex", StartURL: "https://globex.awsapps.com/start", SSORegion: "us-east-1"}))

	c, err := Load(p)
	must(err)
	o := c.Orgs["acme"]
	all := c.DimensionNames()
	for id, want := range map[string]string{
		"012345678901": "env=prod purpose=network owner=platform", // existing values kept
		"123":          "purpose=security",
		"555":          "env=staging purpose=data", // cleared → falls back to rules
	} {
		if got := o.Classify(id, o.Accounts[id][NameKey]).Display(all); got != want {
			t.Errorf("%s: got %q want %q", id, got, want)
		}
	}
	if got := strings.Join(c.Dimension("purpose").Values, ","); got != "data,network,workload,security" {
		t.Errorf("purpose values %q", got)
	}
	if c.Orgs["globex"] == nil {
		t.Error("globex not added")
	}
	data, _ := os.ReadFile(p)
	for _, want := range []string{
		"# my comment survives edits",
		`"012345678901": {name: "Prod Network", env: prod, purpose: network, owner: platform}`,
		`"123": {name: "New Acct", env: "-", purpose: security}`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %q in:\n%s", want, data)
		}
	}
	if err := AddOrg(p, NewOrg{Name: "globex", StartURL: "x", SSORegion: "y"}); err == nil {
		t.Error("duplicate org accepted")
	}
}

func TestAddOrgCreatesFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "config.yaml")
	if err := AddOrg(p, NewOrg{Name: "acme", StartURL: "https://acme.awsapps.com/start/#/", SSORegion: "us-west-2"}); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Orgs["acme"].SSOStartURL != "https://acme.awsapps.com/start" {
		t.Error("start URL")
	}
}
