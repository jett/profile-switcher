// Package sso handles IAM Identity Center login and account/role discovery.
package sso

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sso"
	"github.com/aws/aws-sdk-go-v2/service/ssooidc"
	oidctypes "github.com/aws/aws-sdk-go-v2/service/ssooidc/types"

	"profile-switcher/internal/config"
)

const (
	clientName      = "profile-switcher"
	scopeAccess     = "sso:account:access"
	grantDeviceCode = "urn:ietf:params:oauth:grant-type:device_code"
	grantRefresh    = "refresh_token"
	expirySkew      = 2 * time.Minute
)

// Client talks to the IAM Identity Center OIDC and portal APIs for one org.
type Client struct {
	cfg  *config.Org
	oidc *ssooidc.Client
	sso  *sso.Client
	// Log receives human-readable progress (never stdout, which the shell evals).
	Log func(format string, args ...any)
}

// New builds a Client for an org.
func New(cfg *config.Org) *Client {
	awsCfg := aws.Config{
		Region:           cfg.SSORegion,
		Credentials:      aws.AnonymousCredentials{},
		RetryMaxAttempts: 10, // ListAccountRoles is easily throttled with many accounts.
	}
	return &Client{
		cfg:  cfg,
		oidc: ssooidc.NewFromConfig(awsCfg),
		sso:  sso.NewFromConfig(awsCfg),
		Log:  func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	}
}

// cachedToken matches the AWS CLI / SDK sso-session token cache format so the
// generated profiles work with any AWS tool without a separate login.
type cachedToken struct {
	StartURL              string `json:"startUrl"`
	Region                string `json:"region"`
	AccessToken           string `json:"accessToken"`
	ExpiresAt             string `json:"expiresAt"`
	ClientID              string `json:"clientId,omitempty"`
	ClientSecret          string `json:"clientSecret,omitempty"`
	RegistrationExpiresAt string `json:"registrationExpiresAt,omitempty"`
	RefreshToken          string `json:"refreshToken,omitempty"`
}

func (t *cachedToken) accessValid() bool {
	return t.AccessToken != "" && notExpired(t.ExpiresAt)
}

func (t *cachedToken) registrationValid() bool {
	return t.ClientID != "" && t.ClientSecret != "" && notExpired(t.RegistrationExpiresAt)
}

func notExpired(ts string) bool {
	exp, err := time.Parse(time.RFC3339, ts)
	return err == nil && time.Now().Add(expirySkew).Before(exp)
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// TokenCachePath is where the AWS CLI/SDKs look for a cached SSO token.
// The key is the sso-session name for sso_session profiles, or the start URL
// for legacy profiles that set sso_start_url directly.
func TokenCachePath(key string) string {
	home, _ := os.UserHomeDir()
	sum := sha1.Sum([]byte(key))
	return filepath.Join(home, ".aws", "sso", "cache", hex.EncodeToString(sum[:])+".json")
}

func readToken(key string) *cachedToken {
	data, err := os.ReadFile(TokenCachePath(key))
	if err != nil {
		return nil
	}
	var t cachedToken
	if json.Unmarshal(data, &t) != nil {
		return nil
	}
	return &t
}

// TokenUsable reports, without network calls, whether the AWS SDK can get
// credentials from the cached token for key: the access token is still valid,
// or (sso-session tokens only) it can be refreshed.
func TokenUsable(key string, canRefresh bool) bool {
	t := readToken(key)
	if t == nil {
		return false
	}
	return t.accessValid() || (canRefresh && t.RefreshToken != "" && t.registrationValid())
}

func (c *Client) loadToken() *cachedToken {
	// Prefer the sso-session cache; fall back to a token from a legacy
	// `aws sso login --profile ...`, which is keyed by start URL.
	for _, key := range []string{c.cfg.SSOSessionName, c.cfg.SSOStartURL} {
		if t := readToken(key); t != nil && config.NormalizeStartURL(t.StartURL) == c.cfg.SSOStartURL {
			return t
		}
	}
	return nil
}

// saveToken writes the sso-session cache entry, plus the legacy (start URL
// keyed) entry so existing profiles that set sso_start_url also work. The
// legacy entry omits refresh data, which those profiles cannot use.
func (c *Client) saveToken(t *cachedToken) error {
	legacy := &cachedToken{StartURL: t.StartURL, Region: t.Region, AccessToken: t.AccessToken, ExpiresAt: t.ExpiresAt}
	for key, tok := range map[string]*cachedToken{c.cfg.SSOSessionName: t, c.cfg.SSOStartURL: legacy} {
		p := TokenCachePath(key)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		data, err := json.MarshalIndent(tok, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// AccessToken returns a valid portal access token, refreshing it or running
// the browser device-authorization flow as needed. force skips the cache.
func (c *Client) AccessToken(ctx context.Context, force bool) (string, error) {
	tok := c.loadToken()
	if !force && tok != nil {
		if tok.accessValid() {
			return tok.AccessToken, nil
		}
		if tok.RefreshToken != "" && tok.registrationValid() {
			if err := c.refresh(ctx, tok); err == nil {
				return tok.AccessToken, nil
			}
		}
	}
	if tok == nil {
		tok = &cachedToken{}
	}
	if err := c.deviceLogin(ctx, tok); err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

func (c *Client) refresh(ctx context.Context, tok *cachedToken) error {
	out, err := c.oidc.CreateToken(ctx, &ssooidc.CreateTokenInput{
		ClientId:     aws.String(tok.ClientID),
		ClientSecret: aws.String(tok.ClientSecret),
		GrantType:    aws.String(grantRefresh),
		RefreshToken: aws.String(tok.RefreshToken),
	})
	if err != nil {
		return err
	}
	c.applyToken(tok, out)
	return c.saveToken(tok)
}

func (c *Client) applyToken(tok *cachedToken, out *ssooidc.CreateTokenOutput) {
	tok.StartURL = c.cfg.SSOStartURL
	tok.Region = c.cfg.SSORegion
	tok.AccessToken = aws.ToString(out.AccessToken)
	tok.ExpiresAt = formatTime(time.Now().Add(time.Duration(out.ExpiresIn) * time.Second))
	if out.RefreshToken != nil {
		tok.RefreshToken = *out.RefreshToken
	}
}

func (c *Client) deviceLogin(ctx context.Context, tok *cachedToken) error {
	if !tok.registrationValid() {
		reg, err := c.oidc.RegisterClient(ctx, &ssooidc.RegisterClientInput{
			ClientName: aws.String(clientName),
			ClientType: aws.String("public"),
			Scopes:     []string{scopeAccess},
		})
		if err != nil {
			return fmt.Errorf("register SSO client: %w", err)
		}
		tok.ClientID = aws.ToString(reg.ClientId)
		tok.ClientSecret = aws.ToString(reg.ClientSecret)
		tok.RegistrationExpiresAt = formatTime(time.Unix(reg.ClientSecretExpiresAt, 0))
	}

	auth, err := c.oidc.StartDeviceAuthorization(ctx, &ssooidc.StartDeviceAuthorizationInput{
		ClientId:     aws.String(tok.ClientID),
		ClientSecret: aws.String(tok.ClientSecret),
		StartUrl:     aws.String(c.cfg.SSOStartURL),
	})
	if err != nil {
		return fmt.Errorf("start SSO device authorization: %w", err)
	}

	url := aws.ToString(auth.VerificationUriComplete)
	c.Log("[%s] Opening your browser to sign in to %s", c.cfg.Name, c.cfg.SSOStartURL)
	c.Log("If it does not open, visit:\n  %s\nand confirm the code: %s", url, aws.ToString(auth.UserCode))
	_ = openBrowser(url)

	interval := time.Duration(auth.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(auth.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		out, err := c.oidc.CreateToken(ctx, &ssooidc.CreateTokenInput{
			ClientId:     aws.String(tok.ClientID),
			ClientSecret: aws.String(tok.ClientSecret),
			GrantType:    aws.String(grantDeviceCode),
			DeviceCode:   auth.DeviceCode,
		})
		var pending *oidctypes.AuthorizationPendingException
		var slow *oidctypes.SlowDownException
		switch {
		case err == nil:
			tok.RefreshToken = ""
			c.applyToken(tok, out)
			if err := c.saveToken(tok); err != nil {
				return fmt.Errorf("save SSO token: %w", err)
			}
			c.Log("[%s] Signed in.", c.cfg.Name)
			return nil
		case errors.As(err, &pending):
			continue
		case errors.As(err, &slow):
			interval += 5 * time.Second
			continue
		default:
			return fmt.Errorf("SSO sign-in failed: %w", err)
		}
	}
	return errors.New("SSO sign-in timed out; run the command again")
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
