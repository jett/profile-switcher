package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// The functions in this file edit the config file through yaml.Node so that
// comments and key order written by the user survive.

// NewOrg holds the values `aws-sso-sync add-org` writes.
type NewOrg struct {
	Name, StartURL, SSORegion, DefaultRegion string
}

// AddOrg appends an org to the config file at path, creating the file if needed.
func AddOrg(path string, n NewOrg) error {
	doc, err := loadDoc(path)
	if err != nil {
		return err
	}
	root := doc.Content[0]
	if mapGet(root, "aws_config_file") == nil {
		mapSet(root, "aws_config_file", scalar(defaultAWSConfig))
	}
	if mapGet(root, "dimensions") == nil {
		mapSet(root, "dimensions", &yaml.Node{Kind: yaml.SequenceNode})
	}
	orgs := ensureMap(root, "orgs")
	if mapGet(orgs, n.Name) != nil {
		return fmt.Errorf("org %q already exists in %s", n.Name, path)
	}
	org := &yaml.Node{Kind: yaml.MappingNode}
	mapSet(org, "sso_start_url", scalar(NormalizeStartURL(n.StartURL)))
	mapSet(org, "sso_region", scalar(n.SSORegion))
	if n.DefaultRegion != "" && n.DefaultRegion != n.SSORegion {
		mapSet(org, "default_region", scalar(n.DefaultRegion))
	}
	mapSet(org, "profile_name_template", quoted(defaultNameTemplate))
	mapSet(org, "accounts", &yaml.Node{Kind: yaml.MappingNode})
	mapSet(orgs, n.Name, org)
	return saveDoc(path, doc)
}

// AddDimension adds a dimension, or appends new values to an existing one.
func AddDimension(path, name string, values []string) error {
	doc, err := loadDoc(path)
	if err != nil {
		return err
	}
	dims := ensureSeq(doc.Content[0], "dimensions")
	var dim *yaml.Node
	for _, d := range dims.Content {
		if n := mapGet(d, "name"); n != nil && n.Value == name {
			dim = d
		}
	}
	if dim == nil {
		dim = &yaml.Node{Kind: yaml.MappingNode}
		mapSet(dim, "name", scalar(name))
		dims.Content = append(dims.Content, dim)
	}
	vals := mapGet(dim, "values")
	if vals == nil || vals.Kind != yaml.SequenceNode {
		vals = &yaml.Node{Kind: yaml.SequenceNode}
		mapSet(dim, "values", vals)
	}
	vals.Style = yaml.FlowStyle
	for _, v := range values {
		if !hasScalar(vals, v) {
			vals.Content = append(vals.Content, scalar(v))
		}
	}
	return saveDoc(path, doc)
}

// SetAccount records an account's name and dimension values under
// orgs.<org>.accounts.<id>. Values in tags replace existing ones; other
// dimensions already set for the account are kept. A value of "" clears the
// dimension (so it is asked about again).
func SetAccount(path, org, accountID, accountName string, tags map[string]string, dimOrder []string) error {
	doc, err := loadDoc(path)
	if err != nil {
		return err
	}
	o := mapGet(mapGet(doc.Content[0], "orgs"), org)
	if o == nil || o.Kind != yaml.MappingNode {
		return fmt.Errorf("org %q not found in %s", org, path)
	}
	accts := ensureMap(o, "accounts")
	acct := mapGet(accts, accountID)
	if acct == nil || acct.Kind != yaml.MappingNode {
		acct = &yaml.Node{Kind: yaml.MappingNode}
		mapSetKey(accts, quoted(accountID), acct)
	}
	acct.Style = yaml.FlowStyle // one line per account
	mapSet(acct, NameKey, quoted(accountName))
	for k, v := range tags {
		if v == "" {
			mapDelete(acct, k)
		} else if v == None {
			mapSet(acct, k, quoted(v))
		} else {
			mapSet(acct, k, scalar(v))
		}
	}
	// Keep keys in a stable order: name, then dimensions as configured.
	order := append([]string{NameKey}, dimOrder...)
	sorted := make([]*yaml.Node, 0, len(acct.Content))
	for _, k := range order {
		for i := 0; i+1 < len(acct.Content); i += 2 {
			if acct.Content[i].Value == k {
				sorted = append(sorted, acct.Content[i], acct.Content[i+1])
			}
		}
	}
	for i := 0; i+1 < len(acct.Content); i += 2 {
		if !hasString(order, acct.Content[i].Value) {
			sorted = append(sorted, acct.Content[i], acct.Content[i+1])
		}
	}
	acct.Content = sorted
	return saveDoc(path, doc)
}

func loadDoc(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var doc yaml.Node
	if len(bytes.TrimSpace(data)) > 0 {
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
		doc.HeadComment = "profile-switcher config (aws-sso-sync + awsp). See README.md."
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: top level must be a mapping", path)
	}
	return &doc, nil
}

func saveDoc(path string, doc *yaml.Node) error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	// Never write something we can't load back.
	if _, err := Parse(buf.Bytes()); err != nil {
		return fmt.Errorf("refusing to write invalid config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func mapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func mapSet(m *yaml.Node, key string, val *yaml.Node) { mapSetKey(m, scalar(key), val) }

func mapSetKey(m *yaml.Node, key, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key.Value {
			m.Content[i+1] = val
			return
		}
	}
	m.Content = append(m.Content, key, val)
}

func mapDelete(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

func ensureSeq(m *yaml.Node, key string) *yaml.Node {
	s := mapGet(m, key)
	if s == nil || s.Kind != yaml.SequenceNode {
		s = &yaml.Node{Kind: yaml.SequenceNode}
		mapSet(m, key, s)
	}
	return s
}

func ensureMap(m *yaml.Node, key string) *yaml.Node {
	s := mapGet(m, key)
	if s == nil || s.Kind != yaml.MappingNode {
		s = &yaml.Node{Kind: yaml.MappingNode}
		mapSet(m, key, s)
	}
	return s
}

func hasScalar(seq *yaml.Node, v string) bool {
	for _, n := range seq.Content {
		if n.Value == v {
			return true
		}
	}
	return false
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func scalar(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v} }

// quoted keeps values like account IDs ("012345678901") strings.
func quoted(v string) *yaml.Node {
	n := scalar(v)
	n.Style = yaml.DoubleQuotedStyle
	return n
}
