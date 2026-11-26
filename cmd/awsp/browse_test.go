package main

import (
	"fmt"
	"strings"
	"testing"

	"profile-switcher/internal/config"
)

func testTable() (*table, []row) {
	t := &table{dims: []string{"env", "purpose"}}
	mk := func(org, env, purpose, acct, name, role, profile string) row {
		return row{Org: org, AccountID: acct, AccountName: name, Role: role, Profile: profile,
			Tags: config.Tags{"env": env, "purpose": purpose}}
	}
	rows := []row{
		mk("acme", "dev", "data", "1", "core-dev-data", "Admin", "1_Admin"),
		mk("acme", "prod", "data", "2", "core-prod-data", "Admin", "2_Admin"),
		mk("acme", "prod", "data", "2", "core-prod-data", "Admin", "core-prod-data"),
		mk("acme", "prod", "data", "2", "core-prod-data", "ReadOnly", "2_ReadOnly"),
		mk("acme", "prod", "data", "3", "core-prod-lake", "Admin", "3_Admin"),
		mk("acme", "prod", "network", "4", "core-prod-network", "Admin", "4_Admin"),
		mk("", "", "", "", "", "", "localstack"),
	}
	return t, rows
}

func keys(opts []option) string {
	var k []string
	for _, o := range opts {
		k = append(k, o.label)
	}
	return strings.Join(k, ",")
}

func TestNavWalk(t *testing.T) {
	tb, rows := testTable()
	n := newNav(tb, rows, "core-prod-data")

	lvl, done := n.start()
	if done || n.levels[lvl].title != "org" || keys(n.options(lvl)) != "acme,other" {
		t.Fatalf("start: %s %s", n.levels[lvl].title, keys(n.options(lvl)))
	}
	lvl, _ = n.choose("acme")
	if n.levels[lvl].title != "env" || keys(n.options(lvl)) != "dev,prod" {
		t.Fatalf("env: %s", keys(n.options(lvl)))
	}
	if o := n.options(lvl)[1]; !o.current || o.count != 5 {
		t.Errorf("prod option: %+v", o)
	}
	lvl, _ = n.choose("prod")
	if n.levels[lvl].title != "purpose" || keys(n.options(lvl)) != "data,network" {
		t.Fatalf("purpose: %s", keys(n.options(lvl)))
	}
	lvl, _ = n.choose("data")
	if n.levels[lvl].title != "account" || keys(n.options(lvl)) != "core-prod-data  2,core-prod-lake  3" {
		t.Fatalf("account: %s", keys(n.options(lvl)))
	}
	if got := n.breadcrumb(lvl); got != "acme › prod › data" {
		t.Errorf("breadcrumb %q", got)
	}
	lvl, _ = n.choose("2")
	if n.levels[lvl].title != "role" {
		t.Fatalf("role level expected, got %s", n.levels[lvl].title)
	}
	lvl, _ = n.choose("Admin") // two profiles for this role
	if n.levels[lvl].title != "profile" || keys(n.options(lvl)) != "2_Admin,core-prod-data" {
		t.Fatalf("profile: %s", keys(n.options(lvl)))
	}
	if _, done = n.choose("core-prod-data"); !done || n.result().Profile != "core-prod-data" {
		t.Fatalf("result %v %+v", done, n.result())
	}
}

func TestNavAutoSkipAndBack(t *testing.T) {
	tb, rows := testTable()
	n := newNav(tb, rows, "")
	n.start()
	n.choose("acme")
	// dev has one purpose and one account (skipped) and one role, which is
	// still shown so you see the role before it is used.
	lvl, done := n.choose("dev")
	if done || n.levels[lvl].title != "role" || keys(n.options(lvl)) != "Admin" {
		t.Fatalf("dev: lvl=%d done=%v", lvl, done)
	}
	if got := n.breadcrumb(lvl); got != "acme › dev › data › core-dev-data  1" {
		t.Errorf("breadcrumb %q", got)
	}
	if _, done := n.choose("Admin"); !done || n.result().Profile != "1_Admin" {
		t.Fatal("single profile after role should finish")
	}
	// Back from that role goes to env, skipping the auto-selected levels.
	n = newNav(tb, rows, "")
	n.start()
	n.choose("acme")
	n.choose("dev")
	if prev, _ := n.back(); n.levels[prev].title != "env" {
		t.Fatalf("back from role: %s", n.levels[prev].title)
	}

	n = newNav(tb, rows, "")
	n.start()
	n.choose("acme")
	n.choose("prod")
	lvl, done = n.choose("network") // single account (skipped), single role (shown)
	if done || n.levels[lvl].title != "role" {
		t.Fatalf("network: lvl=%d done=%v", lvl, done)
	}

	// Back from role skips nothing shown in between; back from account → purpose.
	n = newNav(tb, rows, "")
	n.start()
	n.choose("acme")
	n.choose("prod")
	n.choose("data")
	n.choose("2")
	prev, ok := n.back()
	if !ok || n.levels[prev].title != "account" || n.sel[prev] != "2" {
		t.Fatalf("back to account: %s sel=%q", n.levels[prev].title, n.sel[prev])
	}
	prev, _ = n.back()
	prev, _ = n.back()
	prev, _ = n.back()
	if n.levels[prev].title != "org" {
		t.Fatalf("back to org: %s", n.levels[prev].title)
	}
	if _, ok := n.back(); ok {
		t.Fatal("back past first level")
	}

	// Rows outside any org have no role, so the role level is still skipped
	// and picking "other" finishes immediately.
	n = newNav(tb, rows, "")
	n.start()
	if _, done := n.choose(""); !done || n.result().Profile != "localstack" {
		t.Fatal("other org should resolve directly")
	}
}

func TestNavSingleOrgSkipped(t *testing.T) {
	tb, rows := testTable()
	n := newNav(tb, rows[:6], "")
	lvl, _ := n.start()
	if n.levels[lvl].title != "env" {
		t.Fatalf("org level should be skipped, got %s", n.levels[lvl].title)
	}
	if _, ok := n.back(); ok {
		t.Fatal("back should be disabled at the first shown level")
	}
}

func labels(opts []option) string {
	var out []string
	for _, o := range opts {
		if o.sep {
			out = append(out, "----")
		} else {
			out = append(out, o.label)
		}
	}
	return strings.Join(out, ",")
}

func TestRecentBlock(t *testing.T) {
	tb, rows := testTable()
	recent := recentRows(rows, []string{"gone", "4_Admin", "core-prod-data"}, recentShow)
	if len(recent) != 2 || recent[0].Profile != "4_Admin" {
		t.Fatalf("recentRows: %+v", recent)
	}
	n := newNav(tb, rows, "")
	b := &browser{n: n}
	for _, r := range recent {
		b.recents = append(b.recents, option{key: r.Profile, label: r.Profile, recent: &r})
	}
	lvl, _ := n.start()
	b.enter(lvl)
	if got := labels(b.visible()); got != "4_Admin,core-prod-data,----,acme,other" {
		t.Fatalf("first level: %s", got)
	}
	if b.cursor != 0 {
		t.Errorf("cursor should start on most recent, got %d", b.cursor)
	}
	b.move(1)
	b.move(1) // over the separator
	if b.cursor != 3 {
		t.Errorf("move should skip separator, cursor=%d", b.cursor)
	}
	b.move(-1)
	if b.cursor != 1 {
		t.Errorf("move up should skip separator, cursor=%d", b.cursor)
	}
	b.setFilter("other")
	if got := labels(b.visible()); got != "other" {
		t.Errorf("filtered: %s", got)
	}
	b.setFilter("")

	// Recent profiles only on the first level.
	next, _ := n.choose("acme")
	b.enter(next)
	if got := labels(b.visible()); got != "dev,prod" {
		t.Errorf("second level: %s", got)
	}
	// Coming back restores the cursor to the previous choice, not the recents.
	prev, _ := n.back()
	b.enter(prev)
	if vis := b.visible(); vis[b.cursor].label != "acme" {
		t.Errorf("back: cursor on %q", vis[b.cursor].label)
	}
}

func TestHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, p := range []string{"a", "b", "c", "a"} {
		recordHistory(p)
	}
	if got := strings.Join(loadHistory().Recent, ","); got != "a,c,b" {
		t.Fatalf("history %q", got)
	}
	for i := 0; i < historyKeep+5; i++ {
		recordHistory(fmt.Sprint(i))
	}
	if len(loadHistory().Recent) != historyKeep {
		t.Fatal("history not capped")
	}
}
