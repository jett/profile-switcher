package sso

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sso"
	ssotypes "github.com/aws/aws-sdk-go-v2/service/sso/types"
	"golang.org/x/sync/errgroup"
)

// Role is one account + permission set the user can assume.
type Role struct {
	AccountID   string `json:"accountId"`
	AccountName string `json:"accountName"`
	Email       string `json:"email,omitempty"`
	RoleName    string `json:"roleName"`
}

// Inventory is the last fetched account/role list for an org. aws-sso-sync
// writes it; awsp reads it (offline) to show account names.
type Inventory struct {
	Org       string    `json:"org"`
	StartURL  string    `json:"startUrl"`
	FetchedAt time.Time `json:"fetchedAt"`
	Roles     []Role    `json:"roles"`
}

// AccountNames maps account ID to account name.
func (inv *Inventory) AccountNames() map[string]string {
	m := map[string]string{}
	if inv != nil {
		for _, r := range inv.Roles {
			m[r.AccountID] = r.AccountName
		}
	}
	return m
}

// Fetch signs in if needed, lists every account/role available to the user,
// and saves the result as the org's inventory.
func (c *Client) Fetch(ctx context.Context) (*Inventory, error) {
	token, err := c.AccessToken(ctx, false)
	if err != nil {
		return nil, err
	}
	roles, err := c.fetchRoles(ctx, token)
	var unauth *ssotypes.UnauthorizedException
	if errors.As(err, &unauth) {
		// Token was revoked or the session ended server-side; sign in again.
		if token, err = c.AccessToken(ctx, true); err != nil {
			return nil, err
		}
		roles, err = c.fetchRoles(ctx, token)
	}
	if err != nil {
		return nil, err
	}
	inv := &Inventory{Org: c.cfg.Name, StartURL: c.cfg.SSOStartURL, FetchedAt: time.Now().UTC(), Roles: roles}
	return inv, SaveInventory(inv)
}

func (c *Client) fetchRoles(ctx context.Context, token string) ([]Role, error) {
	var accounts []ssotypes.AccountInfo
	p := sso.NewListAccountsPaginator(c.sso, &sso.ListAccountsInput{AccessToken: aws.String(token)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, page.AccountList...)
	}

	var (
		mu    sync.Mutex
		roles []Role
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for _, acct := range accounts {
		g.Go(func() error {
			rp := sso.NewListAccountRolesPaginator(c.sso, &sso.ListAccountRolesInput{
				AccessToken: aws.String(token),
				AccountId:   acct.AccountId,
			})
			for rp.HasMorePages() {
				page, err := rp.NextPage(gctx)
				if err != nil {
					return err
				}
				mu.Lock()
				for _, r := range page.RoleList {
					roles = append(roles, Role{
						AccountID:   aws.ToString(acct.AccountId),
						AccountName: aws.ToString(acct.AccountName),
						Email:       aws.ToString(acct.EmailAddress),
						RoleName:    aws.ToString(r.RoleName),
					})
				}
				mu.Unlock()
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	sort.Slice(roles, func(i, j int) bool {
		a, b := roles[i], roles[j]
		if !strings.EqualFold(a.AccountName, b.AccountName) {
			return strings.ToLower(a.AccountName) < strings.ToLower(b.AccountName)
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		return a.RoleName < b.RoleName
	})
	return roles, nil
}

// inventoryPath is $XDG_STATE_HOME/profile-switcher/inventory-<org>.json
// (default ~/.local/state/...). It is state, not cache: awsp needs the account
// names in it to classify profiles by rules, and macOS cleanup tools empty
// ~/Library/Caches.
func inventoryPath(org string) string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "profile-switcher", "inventory-"+org+".json")
}

// legacyInventoryPath is where inventories were saved before they moved to
// the state directory. It is only read.
func legacyInventoryPath(org string) string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "profile-switcher", "inventory-"+org+".json")
}

// LoadInventory returns the saved inventory for an org, or nil.
func LoadInventory(org, startURL string) *Inventory {
	for _, p := range []string{inventoryPath(org), legacyInventoryPath(org)} {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var inv Inventory
		if json.Unmarshal(data, &inv) == nil && inv.StartURL == startURL {
			return &inv
		}
	}
	return nil
}

// SaveInventory writes an org's inventory.
func SaveInventory(inv *Inventory) error {
	p := inventoryPath(inv.Org)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o600)
}
