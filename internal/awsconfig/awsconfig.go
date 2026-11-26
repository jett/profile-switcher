// Package awsconfig reads the AWS shared config file and edits the sections
// that aws-sso-sync owns.
//
// aws-sso-sync only ever writes between its own marker lines:
//
//	# BEGIN aws-sso-sync: <org>
//	...
//	# END aws-sso-sync: <org>
//
// Every line outside those markers is preserved byte-for-byte.
package awsconfig

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const markerTool = "aws-sso-sync"

var (
	headerRE = regexp.MustCompile(`^\s*\[\s*([^\]]+?)\s*\]\s*$`)
	keyRE    = regexp.MustCompile(`^([^\s=#;][^=]*?)\s*=\s*(.*?)\s*$`)
	beginRE  = regexp.MustCompile(`^#\s*BEGIN\s+` + markerTool + `:\s*(\S+)\s*$`)
	endRE    = regexp.MustCompile(`^#\s*END\s+` + markerTool + `:\s*(\S+)\s*$`)
)

// BeginMarker / EndMarker are the lines delimiting an org's managed section.
func BeginMarker(org string) string { return "# BEGIN " + markerTool + ": " + org }
func EndMarker(org string) string   { return "# END " + markerTool + ": " + org }

// Kind is the type of a config section.
type Kind int

const (
	KindOther Kind = iota
	KindProfile
	KindSSOSession
)

// Section is one [header] block.
type Section struct {
	Kind Kind
	Name string // profile or sso-session name
	Keys map[string]string
	// Managed is the org whose marked section contains this block ("" if none).
	Managed string
}

// File is a parsed AWS config file.
type File struct {
	Sections []*Section
	// ManagedOrgs lists orgs with a marked section, in file order.
	ManagedOrgs []string
}

// Profiles returns the profile sections in file order.
func (f *File) Profiles() []*Section {
	var out []*Section
	for _, s := range f.Sections {
		if s.Kind == KindProfile {
			out = append(out, s)
		}
	}
	return out
}

// SSOSession returns the named [sso-session] block, if any.
func (f *File) SSOSession(name string) *Section {
	for _, s := range f.Sections {
		if s.Kind == KindSSOSession && s.Name == name {
			return s
		}
	}
	return nil
}

// Parse reads config file content. It is lenient: unknown lines are ignored.
func Parse(content string) (*File, error) {
	f := &File{}
	var cur *Section
	managed := ""
	nested := false
	for i, line := range strings.Split(content, "\n") {
		if m := beginRE.FindStringSubmatch(line); m != nil {
			if managed != "" {
				return nil, fmt.Errorf("line %d: %q starts before %q ends", i+1, BeginMarker(m[1]), EndMarker(managed))
			}
			managed = m[1]
			f.ManagedOrgs = append(f.ManagedOrgs, managed)
			cur = nil
			continue
		}
		if m := endRE.FindStringSubmatch(line); m != nil {
			if m[1] != managed {
				return nil, fmt.Errorf("line %d: unexpected %q", i+1, line)
			}
			managed, cur = "", nil
			continue
		}
		if m := headerRE.FindStringSubmatch(line); m != nil {
			cur = newSection(m[1], managed)
			f.Sections = append(f.Sections, cur)
			nested = false
			continue
		}
		t := strings.TrimSpace(line)
		if cur == nil || t == "" || t[0] == '#' || t[0] == ';' {
			continue
		}
		// Indented lines after "key =" are nested values (e.g. s3 settings).
		if nested && (line[0] == ' ' || line[0] == '\t') {
			continue
		}
		if m := keyRE.FindStringSubmatch(t); m != nil {
			cur.Keys[m[1]] = m[2]
			nested = m[2] == ""
		}
	}
	if managed != "" {
		return nil, fmt.Errorf("%q has no matching %q", BeginMarker(managed), EndMarker(managed))
	}
	return f, nil
}

func newSection(header, managed string) *Section {
	h := strings.Fields(header)
	s := &Section{Keys: map[string]string{}, Managed: managed}
	switch {
	case len(h) == 1 && h[0] == "default":
		s.Kind, s.Name = KindProfile, "default"
	case len(h) == 2 && h[0] == "profile":
		s.Kind, s.Name = KindProfile, h[1]
	case len(h) == 2 && h[0] == "sso-session":
		s.Kind, s.Name = KindSSOSession, h[1]
	default:
		s.Name = strings.Join(h, " ")
	}
	return s
}

// ProfileHeader returns the section header for a profile name.
func ProfileHeader(name string) string {
	if name == "default" {
		return "[default]"
	}
	return "[profile " + name + "]"
}

// SSOSessionHeader returns the section header for an sso-session.
func SSOSessionHeader(name string) string { return "[sso-session " + name + "]" }

// ReplaceManaged replaces the org's marked section with body (lines without
// markers), appending it at the end of the file if it does not exist.
func ReplaceManaged(content, org string, body []string) (string, error) {
	lines, start, end, err := locate(content, org)
	if err != nil {
		return "", err
	}
	block := append([]string{BeginMarker(org)}, body...)
	block = append(block, EndMarker(org))
	if start < 0 {
		if n := len(lines); n > 0 && strings.TrimSpace(lines[n-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, block...)
	} else {
		lines = append(lines[:start], append(block, lines[end+1:]...)...)
	}
	return join(lines), nil
}

// RemoveManaged deletes the org's marked section (markers included) and one
// blank separator line before it. It reports whether a section was found.
func RemoveManaged(content, org string) (string, bool, error) {
	lines, start, end, err := locate(content, org)
	if err != nil || start < 0 {
		return content, false, err
	}
	rest := lines[end+1:]
	if start > 0 && strings.TrimSpace(lines[start-1]) == "" {
		start--
	}
	lines = append(lines[:start], rest...)
	return join(lines), true, nil
}

func locate(content, org string) (lines []string, start, end int, err error) {
	if content != "" {
		lines = strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	}
	start, end = -1, -1
	for i, l := range lines {
		if m := beginRE.FindStringSubmatch(l); m != nil && m[1] == org {
			if start >= 0 {
				return nil, 0, 0, fmt.Errorf("duplicate %q", BeginMarker(org))
			}
			start = i
		}
		if m := endRE.FindStringSubmatch(l); m != nil && m[1] == org && start >= 0 && end < 0 {
			end = i
		}
	}
	if start >= 0 && end < 0 {
		return nil, 0, 0, fmt.Errorf("%q has no matching %q", BeginMarker(org), EndMarker(org))
	}
	return lines, start, end, nil
}

func join(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// ReadFile returns the file content ("" if it does not exist).
func ReadFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	return string(b), err
}

// WriteFile atomically replaces path with content, following symlinks,
// keeping permissions, and first copying the old file to path+".aws-sso-sync.bak".
func WriteFile(path, content string) error {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
		if err := copyFile(path, path+".aws-sso-sync.bak", mode); err != nil {
			return fmt.Errorf("backup %s: %w", path, err)
		}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
