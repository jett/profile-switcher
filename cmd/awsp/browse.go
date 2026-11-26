package main

import (
	"fmt"
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/mattn/go-runewidth"

	"profile-switcher/internal/config"
)

// The hierarchical selector: org → each dimension → account → role → profile.
// Levels with a single choice are selected automatically and skipped, both
// going forward and going back, except levels marked always (role), so you
// always see which role you are about to use.

// level is one step of the hierarchy.
type level struct {
	title  string
	always bool             // show even with a single choice (unless that choice is empty)
	key    func(row) string // groups rows; must be stable for a given row
	label  func(row) string
}

type option struct {
	key, label string
	count      int
	current    bool // leads to the active AWS_PROFILE

	// Only for the recent-profiles block on the first level:
	recent *row   // selecting it picks this profile directly
	detail string // org / classification / account / role
	sep    bool   // the "----" line between recent profiles and choices
}

// nav is the selection state, independent of any terminal.
type nav struct {
	rows    []row
	levels  []level
	current string   // active AWS_PROFILE
	sel     []string // selected key per level
	stack   []int    // levels shown to the user (had >1 option), in order
}

func newNav(t *table, rows []row, current string) *nav {
	levels := []level{{
		title: "org",
		key:   func(r row) string { return r.Org },
		label: func(r row) string { return orOther(r.Org) },
	}}
	for _, d := range t.dims {
		levels = append(levels, level{
			title: d,
			key:   func(r row) string { return r.Tags[d] },
			label: func(r row) string { return tagLabel(r.Tags[d]) },
		})
	}
	levels = append(levels,
		level{
			title: "account",
			key:   func(r row) string { return r.AccountID },
			label: func(r row) string {
				switch {
				case r.AccountName != "" && r.AccountID != "":
					return r.AccountName + "  " + r.AccountID
				case r.AccountID != "":
					return r.AccountID
				}
				return "(no account)"
			},
		},
		level{
			title:  "role",
			always: true,
			key:    func(r row) string { return r.Role },
			label:  func(r row) string { return dash(r.Role) },
		},
		level{
			title: "profile",
			key:   func(r row) string { return r.Profile },
			label: func(r row) string { return r.Profile },
		},
	)
	return &nav{rows: rows, levels: levels, current: current, sel: make([]string, len(levels))}
}

func orOther(org string) string {
	if org == "" {
		return "other"
	}
	return org
}

func tagLabel(v string) string {
	switch v {
	case "":
		return "(unclassified)"
	case config.None:
		return "(none)"
	}
	return v
}

// matching returns rows that match the selections of levels before i.
func (n *nav) matching(i int) []row {
	var out []row
	for _, r := range n.rows {
		ok := true
		for j := 0; j < i && ok; j++ {
			ok = n.levels[j].key(r) == n.sel[j]
		}
		if ok {
			out = append(out, r)
		}
	}
	return out
}

// options lists level i's choices in row order (rows are pre-sorted by the
// configured org, dimension and name order).
func (n *nav) options(i int) []option {
	var opts []option
	idx := map[string]int{}
	for _, r := range n.matching(i) {
		k := n.levels[i].key(r)
		j, ok := idx[k]
		if !ok {
			j = len(opts)
			idx[k] = j
			opts = append(opts, option{key: k, label: n.levels[i].label(r)})
		}
		opts[j].count++
		opts[j].current = opts[j].current || (n.current != "" && r.Profile == n.current)
	}
	return opts
}

// advance auto-selects single-choice levels from i onward. It returns the next
// level to show, or done=true when every level is selected.
func (n *nav) advance(i int) (next int, done bool) {
	for ; i < len(n.levels); i++ {
		opts := n.options(i)
		if len(opts) != 1 || (n.levels[i].always && opts[0].key != "") {
			n.stack = append(n.stack, i)
			return i, false
		}
		n.sel[i] = opts[0].key
	}
	return len(n.levels), true
}

// start returns the first level to show (or done if there is only one row).
func (n *nav) start() (int, bool) { return n.advance(0) }

// choose selects key at the level on top of the stack and moves forward.
func (n *nav) choose(key string) (next int, done bool) {
	i := n.stack[len(n.stack)-1]
	n.sel[i] = key
	return n.advance(i + 1)
}

// back returns to the previously shown level. ok is false at the first level.
// The previous selection is kept so the cursor can return to it.
func (n *nav) back() (prev int, ok bool) {
	if len(n.stack) < 2 {
		return n.stack[0], false
	}
	n.stack = n.stack[:len(n.stack)-1]
	prev = n.stack[len(n.stack)-1]
	for j := prev + 1; j < len(n.sel); j++ {
		n.sel[j] = ""
	}
	return prev, true
}

// result is the selected row once advance/choose reports done.
func (n *nav) result() row { return n.matching(len(n.levels))[0] }

// breadcrumb describes the selections before level i.
func (n *nav) breadcrumb(i int) string {
	var parts []string
	rows := n.matching(i)
	if len(rows) == 0 {
		return ""
	}
	for j := 0; j < i; j++ {
		l := n.levels[j].label(rows[0])
		if l == "(unclassified)" || l == "(none)" || l == "(no account)" || l == "-" {
			continue
		}
		parts = append(parts, l)
	}
	return strings.Join(parts, " › ")
}

// ---------------------------------------------------------------- terminal UI

// browse runs the hierarchical selector on the terminal (/dev/tty). recent
// profiles are listed above the first level's choices.
func browse(t *table, rows []row, current string, recent []row) (row, error) {
	n := newNav(t, rows, current)
	lvl, done := n.start()
	if done {
		return n.result(), nil
	}
	s, err := tcell.NewScreen()
	if err != nil {
		return row{}, err
	}
	if err := s.Init(); err != nil {
		return row{}, err
	}
	defer s.Fini()

	ui := &browser{s: s, n: n}
	for _, r := range recent {
		ui.recents = append(ui.recents, option{
			key: r.Profile, label: r.Profile, current: r.Profile == current, recent: &r,
			detail: strings.Join(nonEmpty(r.Org, r.Tags.Display(t.dims), r.AccountName, r.Role), " · "),
		})
	}
	ui.enter(lvl)
	for {
		ui.draw()
		switch ev := s.PollEvent().(type) {
		case *tcell.EventResize:
			s.Sync()
		case *tcell.EventKey:
			switch ev.Key() {
			case tcell.KeyCtrlC:
				return row{}, errCancelled
			case tcell.KeyEscape:
				if ui.filter != "" {
					ui.setFilter("")
				} else {
					return row{}, errCancelled
				}
			case tcell.KeyUp, tcell.KeyCtrlP:
				ui.move(-1)
			case tcell.KeyDown, tcell.KeyCtrlN:
				ui.move(1)
			case tcell.KeyPgUp:
				ui.move(-ui.pageSize())
			case tcell.KeyPgDn:
				ui.move(ui.pageSize())
			case tcell.KeyHome:
				ui.move(-len(ui.visible()))
			case tcell.KeyEnd:
				ui.move(len(ui.visible()))
			case tcell.KeyRight, tcell.KeyEnter, tcell.KeyTab:
				vis := ui.visible()
				if len(vis) == 0 || vis[ui.cursor].sep {
					continue
				}
				if r := vis[ui.cursor].recent; r != nil {
					return *r, nil
				}
				next, done := n.choose(vis[ui.cursor].key)
				if done {
					return n.result(), nil
				}
				ui.enter(next)
			case tcell.KeyLeft, tcell.KeyBacktab:
				if prev, ok := n.back(); ok {
					ui.enter(prev)
				}
			case tcell.KeyBackspace, tcell.KeyBackspace2:
				if r := []rune(ui.filter); len(r) > 0 {
					ui.setFilter(string(r[:len(r)-1]))
				}
			case tcell.KeyRune:
				// q quits, unless a filter is being typed (so "sql" still works).
				if ev.Rune() == 'q' && ui.filter == "" {
					return row{}, errCancelled
				}
				ui.setFilter(ui.filter + string(ev.Rune()))
			}
		}
	}
}

type browser struct {
	s       tcell.Screen
	n       *nav
	lvl     int
	opts    []option
	recents []option // most recently selected profiles
	filter  string
	cursor  int // index into visible()
	top     int // first visible line
}

// showRecents is true on the first level shown.
func (b *browser) showRecents() bool { return len(b.n.stack) == 1 && len(b.recents) > 0 }

// enter shows level i. The cursor goes to the previous selection when coming
// back, else to the most recent profile, else to the option leading to the
// current profile.
func (b *browser) enter(i int) {
	b.lvl, b.opts, b.filter, b.cursor, b.top = i, b.n.options(i), "", 0, 0
	vis := b.visible()
	prev, cur := -1, -1
	for j, o := range vis {
		if o.recent != nil || o.sep {
			continue
		}
		if b.n.sel[i] != "" && o.key == b.n.sel[i] && prev < 0 {
			prev = j
		}
		if o.current && cur < 0 {
			cur = j
		}
	}
	switch {
	case prev >= 0:
		b.cursor = prev
	case b.showRecents():
		b.cursor = 0
	case cur >= 0:
		b.cursor = cur
	}
}

func matchFilter(o option, f string) bool {
	return f == "" || strings.Contains(strings.ToLower(o.label+" "+o.detail), f)
}

// visible returns the recent profiles (first level only), a separator, and
// the level's choices, all narrowed by the filter.
func (b *browser) visible() []option {
	f := strings.ToLower(b.filter)
	var recents, opts []option
	if b.showRecents() {
		for _, o := range b.recents {
			if matchFilter(o, f) {
				recents = append(recents, o)
			}
		}
	}
	for _, o := range b.opts {
		if matchFilter(o, f) {
			opts = append(opts, o)
		}
	}
	if len(recents) > 0 && len(opts) > 0 {
		recents = append(recents, option{sep: true})
	}
	return append(recents, opts...)
}

func (b *browser) setFilter(f string) {
	b.filter, b.cursor, b.top = f, 0, 0
}

// move moves the cursor by d, stepping over the separator.
func (b *browser) move(d int) {
	vis := b.visible()
	n := len(vis)
	if n == 0 {
		return
	}
	c := max(0, min(n-1, b.cursor+d))
	if vis[c].sep {
		switch {
		case d > 0 && c+1 < n, d < 0 && c == 0:
			c++
		default:
			c--
		}
	}
	b.cursor = c
}

func (b *browser) pageSize() int {
	_, h := b.s.Size()
	return max(1, h-5)
}

func (b *browser) draw() {
	s := b.s
	s.Clear()
	w, h := s.Size()
	dim := tcell.StyleDefault.Foreground(tcell.ColorGray)
	bold := tcell.StyleDefault.Bold(true)

	crumb := b.n.breadcrumb(b.lvl)
	x := put(s, 0, 0, w, "AWS profile", bold)
	if crumb != "" {
		x = put(s, x, 0, w, "  "+crumb, tcell.StyleDefault)
	}
	x = put(s, 0, 1, w, b.n.levels[b.lvl].title+"> ", bold.Foreground(tcell.ColorTeal))
	put(s, x, 1, w, b.filter+"█", tcell.StyleDefault)

	vis := b.visible()
	if b.cursor >= len(vis) {
		b.cursor = max(0, len(vis)-1)
	}
	rows := b.pageSize()
	if b.cursor < b.top {
		b.top = b.cursor
	}
	if b.cursor >= b.top+rows {
		b.top = b.cursor - rows + 1
	}
	labelW, recentW := 0, 0
	for _, o := range vis {
		if o.recent != nil {
			recentW = max(recentW, runewidth.StringWidth(o.label))
		} else {
			labelW = max(labelW, runewidth.StringWidth(o.label))
		}
	}
	for line := 0; line < rows && b.top+line < len(vis); line++ {
		i := b.top + line
		o := vis[i]
		if o.sep {
			put(s, 0, 2+line, w, "  ----", dim)
			continue
		}
		style, detailStyle := tcell.StyleDefault, dim
		prefix := "  "
		if i == b.cursor {
			style, detailStyle = style.Reverse(true), style.Reverse(true)
			prefix = "▸ "
		}
		mark := "  "
		if o.current {
			mark = "* "
		}
		if o.recent != nil {
			x := put(s, 0, 2+line, w, prefix+mark+runewidth.FillRight(o.label, recentW)+"   ", style)
			put(s, x, 2+line, w, runewidth.FillRight(o.detail, max(0, w-x)), detailStyle)
			continue
		}
		text := prefix + mark + runewidth.FillRight(o.label, labelW)
		if b.lvl < len(b.n.levels)-1 {
			text += fmt.Sprintf("   %d", o.count)
		}
		put(s, 0, 2+line, w, runewidth.FillRight(text, w), style)
	}
	if len(vis) == 0 {
		put(s, 2, 2, w, "no matches", dim)
	}
	help := "↑/↓ move   →/enter select   ← back   type to filter   q/esc quit"
	if len(b.n.stack) < 2 {
		help = "↑/↓ move   →/enter select   type to filter   q/esc quit"
	}
	if b.filter != "" {
		help = strings.Replace(help, "q/esc quit", "esc clear filter", 1)
	}
	shown := 0
	for _, o := range vis {
		if o.recent == nil && !o.sep {
			shown++
		}
	}
	put(s, 0, h-1, w, fmt.Sprintf("%d/%d  %s", shown, len(b.opts), help), dim)
	s.Show()
}

// put writes text at (x, y), clipped to width w, and returns the next x.
func put(s tcell.Screen, x, y, w int, text string, style tcell.Style) int {
	for _, r := range text {
		rw := runewidth.RuneWidth(r)
		if x+rw > w {
			break
		}
		s.SetContent(x, y, r, nil, style)
		x += rw
	}
	return x
}
