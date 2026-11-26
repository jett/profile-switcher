package awsconfig

import (
	"strings"
	"testing"
)

const sample = `[default]
region = us-east-1

[profile 111_Admin]
sso_start_url = https://x.awsapps.com/start
sso_region = us-west-2
sso_account_id = 111
sso_role_name = Admin
s3 =
  max_concurrent_requests = 20
region = us-west-2

# BEGIN aws-sso-sync: acme
[sso-session acme]
sso_start_url = https://x.awsapps.com/start
[profile 222_Dev]
sso_session = acme
sso_account_id = 222
sso_role_name = Dev
# END aws-sso-sync: acme

# hand-written, keep me
[profile localstack]
endpoint_url = http://localhost:4566
`

func TestParse(t *testing.T) {
	f, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	ps := f.Profiles()
	if len(ps) != 4 {
		t.Fatalf("want 4 profiles, got %d", len(ps))
	}
	if p := ps[1]; p.Name != "111_Admin" || p.Keys["sso_role_name"] != "Admin" || p.Keys["region"] != "us-west-2" || p.Managed != "" {
		t.Errorf("bad profile: %+v", p)
	}
	if _, ok := ps[1].Keys["max_concurrent_requests"]; ok {
		t.Error("nested key leaked into profile")
	}
	if ps[2].Managed != "acme" || ps[3].Managed != "" {
		t.Error("managed ownership wrong")
	}
	if s := f.SSOSession("acme"); s == nil || s.Managed != "acme" {
		t.Error("sso-session not parsed")
	}
	if len(f.ManagedOrgs) != 1 || f.ManagedOrgs[0] != "acme" {
		t.Errorf("managed orgs: %v", f.ManagedOrgs)
	}
}

func TestReplaceManaged(t *testing.T) {
	out, err := ReplaceManaged(sample, "acme", []string{"[profile 333_New]", "sso_session = acme"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "222_Dev") || !strings.Contains(out, "333_New") {
		t.Fatalf("section not replaced:\n%s", out)
	}
	// Everything outside the markers is untouched.
	before, _, _ := strings.Cut(sample, BeginMarker("acme"))
	_, after, _ := strings.Cut(sample, EndMarker("acme"))
	if !strings.HasPrefix(out, before) || !strings.HasSuffix(out, after) {
		t.Fatalf("content outside markers changed:\n%s", out)
	}

	// New org is appended after a blank line.
	out2, err := ReplaceManaged(out, "other", []string{"[profile o]"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out2, "endpoint_url = http://localhost:4566\n\n# BEGIN aws-sso-sync: other\n[profile o]\n# END aws-sso-sync: other\n") {
		t.Fatalf("append wrong:\n%s", out2)
	}
	if again, _ := ReplaceManaged(out2, "other", []string{"[profile o]"}); again != out2 {
		t.Fatal("not idempotent")
	}
}

func TestRemoveManaged(t *testing.T) {
	out, found, err := RemoveManaged(sample, "acme")
	if err != nil || !found {
		t.Fatal(err, found)
	}
	want := strings.Replace(sample, "\n# BEGIN aws-sso-sync: acme\n[sso-session acme]\nsso_start_url = https://x.awsapps.com/start\n[profile 222_Dev]\nsso_session = acme\nsso_account_id = 222\nsso_role_name = Dev\n# END aws-sso-sync: acme\n", "", 1)
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	if _, found, _ := RemoveManaged(out, "acme"); found {
		t.Fatal("found after removal")
	}
}

func TestUnterminatedMarker(t *testing.T) {
	if _, err := Parse("# BEGIN aws-sso-sync: a\n[profile x]\n"); err == nil {
		t.Fatal("want error")
	}
	if _, err := ReplaceManaged("# BEGIN aws-sso-sync: a\n", "a", nil); err == nil {
		t.Fatal("want error")
	}
}
