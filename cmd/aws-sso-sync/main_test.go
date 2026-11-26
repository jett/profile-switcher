package main

import (
	"strings"
	"testing"

	"profile-switcher/internal/awsconfig"
	"profile-switcher/internal/config"
	"profile-switcher/internal/sso"
)

func TestPlanSection(t *testing.T) {
	cfg, err := config.Parse([]byte(`
dimensions:
  - name: env
    values: [dev, prod]
  - name: purpose
    values: [data, workload]
orgs:
  acme:
    sso_start_url: https://acme.awsapps.com/start
    sso_region: us-west-2
    output: json
    accounts:
      "111": {name: Prod, env: prod, purpose: data}
      "222": {name: Dev, env: dev, purpose: workload}
`))
	if err != nil {
		t.Fatal(err)
	}
	org := cfg.Orgs["acme"]
	inv := &sso.Inventory{Roles: []sso.Role{
		{AccountID: "111", AccountName: "Prod", RoleName: "Admin"},
		{AccountID: "222", AccountName: "Dev", RoleName: "Admin"},
		{AccountID: "333", AccountName: "Mystery", RoleName: "Admin"},
		{AccountID: "444", AccountName: "Hand", RoleName: "Admin"},
	}}
	existing := `[profile 444_Admin]
sso_start_url = https://acme.awsapps.com/start

# BEGIN aws-sso-sync: acme
[profile 999_Gone]
sso_session = acme
[profile 222_Admin]
sso_session = acme
# END aws-sso-sync: acme
`
	f, err := awsconfig.Parse(existing)
	if err != nil {
		t.Fatal(err)
	}
	p, err := planSection(cfg, org, inv, f)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.added, ",") != "111_Admin,333_Admin" ||
		strings.Join(p.removed, ",") != "999_Gone" ||
		strings.Join(p.unchanged, ",") != "222_Admin" ||
		strings.Join(p.skipped, ",") != "444_Admin" ||
		p.unclassified != 2 { // 333 and 444
		t.Fatalf("plan: %+v", p)
	}
	body := strings.Join(p.body, "\n")
	dev, prod, unc := strings.Index(body, "===== env: dev"), strings.Index(body, "===== env: prod"), strings.Index(body, "===== env: unclassified")
	if !(dev >= 0 && dev < prod && prod < unc) {
		t.Fatalf("groups out of order:\n%s", body)
	}
	for _, want := range []string{"[sso-session acme]", "# Prod (111)  env=prod purpose=data\n[profile 111_Admin]\nsso_session = acme\nsso_account_id = 111\nsso_role_name = Admin\nregion = us-west-2\noutput = json"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "444_Admin") {
		t.Error("hand-written profile was duplicated")
	}
}
