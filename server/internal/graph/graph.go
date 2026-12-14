// Package graph is a small Microsoft Graph client used to test credentials
// and discover users, sites and groups. Backups themselves go through the
// engine.
package graph

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

var (
	LoginBase = "https://login.microsoftonline.com"
	GraphBase = "https://graph.microsoft.com/v1.0"
)

// Application permissions. Backup and export only read, so a read-only app
// registration works; restoring into the tenant needs the write set.
var (
	// RequiredRoles are needed for mail, calendar, contact, OneDrive and
	// SharePoint backups.
	RequiredRoles = []string{
		"Mail.Read",
		"MailboxSettings.Read",
		"Calendars.Read",
		"Contacts.Read",
		"Files.Read.All",
		"Sites.Read.All",
		"User.Read.All",
		"Directory.Read.All",
	}
	// TeamsRoles are needed only for Groups and Teams backups.
	TeamsRoles = []string{
		"Group.Read.All",
		"ChannelMessage.Read.All",
		"ChannelSettings.Read.All",
		"TeamMember.Read.All",
		"TeamSettings.Read.All",
		"Member.Read.Hidden",
	}
	// RestoreRoles are needed only to restore back into the tenant.
	RestoreRoles = []string{
		"Mail.ReadWrite",
		"Calendars.ReadWrite",
		"Contacts.ReadWrite",
		"Files.ReadWrite.All",
		"Sites.FullControl.All",
	}
)

// implies lists stronger permissions that also grant a read permission.
var implies = map[string][]string{
	"Mail.Read":           {"Mail.ReadWrite"},
	"Calendars.Read":      {"Calendars.ReadWrite"},
	"Contacts.Read":       {"Contacts.ReadWrite"},
	"Files.Read.All":      {"Files.ReadWrite.All"},
	"Sites.Read.All":      {"Sites.ReadWrite.All", "Sites.Manage.All", "Sites.FullControl.All"},
	"Sites.ReadWrite.All": {"Sites.Manage.All", "Sites.FullControl.All"},
	"Group.Read.All":      {"Group.ReadWrite.All"},
	"Directory.Read.All":  {"Directory.ReadWrite.All"},
	"User.Read.All":       {"User.ReadWrite.All", "Directory.Read.All", "Directory.ReadWrite.All"},
}

func missing(have map[string]bool, want []string) []string {
	var out []string

	for _, r := range want {
		ok := have[r]
		for _, alt := range implies[r] {
			ok = ok || have[alt]
		}

		if !ok {
			out = append(out, r)
		}
	}

	return out
}

type Client struct {
	TenantID     string
	ClientID     string
	ClientSecret string
	HTTP         *http.Client

	token   string
	expires time.Time
	roles   []string
}

func New(tenant, clientID, secret string) *Client {
	return &Client{TenantID: tenant, ClientID: clientID, ClientSecret: secret, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

type tokenResp struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	Error       string `json:"error"`
	ErrorDesc   string `json:"error_description"`
}

func (c *Client) auth(ctx context.Context) error {
	if c.token != "" && time.Now().Before(c.expires) {
		return nil
	}

	form := url.Values{
		"client_id":     {c.ClientID},
		"client_secret": {c.ClientSecret},
		"scope":         {"https://graph.microsoft.com/.default"},
		"grant_type":    {"client_credentials"},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		LoginBase+"/"+url.PathEscape(c.TenantID)+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("reaching Microsoft sign-in: %w", err)
	}
	defer resp.Body.Close()

	var tr tokenResp
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return fmt.Errorf("reading sign-in response: %w", err)
	}

	if tr.AccessToken == "" {
		msg := tr.ErrorDesc
		if i := strings.Index(msg, "\r\n"); i > 0 {
			msg = msg[:i]
		}

		return fmt.Errorf("sign-in failed: %s %s", tr.Error, msg)
	}

	c.token = tr.AccessToken
	c.expires = time.Now().Add(time.Duration(tr.ExpiresIn-60) * time.Second)
	c.roles = rolesFromToken(tr.AccessToken)

	return nil
}

func rolesFromToken(tok string) []string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return nil
	}

	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}

	var claims struct {
		Roles []string `json:"roles"`
	}

	_ = json.Unmarshal(b, &claims)
	sort.Strings(claims.Roles)

	return claims.Roles
}

func (c *Client) get(ctx context.Context, u string, out any) error {
	if err := c.auth(ctx); err != nil {
		return err
	}

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}

		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("ConsistencyLevel", "eventual")

		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests && attempt < 5 {
			wait := 5 * time.Second
			if s := resp.Header.Get("Retry-After"); s != "" {
				if d, err := time.ParseDuration(s + "s"); err == nil {
					wait = d
				}
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}

			continue
		}

		if resp.StatusCode >= 300 {
			var ge struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}

			_ = json.Unmarshal(body, &ge)

			return fmt.Errorf("graph %d %s: %s", resp.StatusCode, ge.Error.Code, ge.Error.Message)
		}

		return json.Unmarshal(body, out)
	}
}

type page[T any] struct {
	Value    []T    `json:"value"`
	NextLink string `json:"@odata.nextLink"`
}

func getAll[T any](ctx context.Context, c *Client, u string) ([]T, error) {
	var out []T

	for u != "" {
		var p page[T]
		if err := c.get(ctx, u, &p); err != nil {
			return out, err
		}

		out = append(out, p.Value...)
		u = p.NextLink
	}

	return out, nil
}

// TestResult reports what a credential test found.
type TestResult struct {
	OK           bool     `json:"ok"`
	Message      string   `json:"message"`
	Roles        []string `json:"roles"`
	MissingRoles []string `json:"missingRoles"` // needed for backups
	MissingTeams []string `json:"missingTeams"` // needed for Groups/Teams backups
	ReadOnly     bool     `json:"readOnly"`     // no write permissions: restore to tenant unavailable
	SampleUser   string   `json:"sampleUser"`
}

// Test signs in and reads one user.
func (c *Client) Test(ctx context.Context) TestResult {
	if err := c.auth(ctx); err != nil {
		return TestResult{Message: err.Error()}
	}

	res := TestResult{Roles: c.roles}

	have := map[string]bool{}
	for _, r := range c.roles {
		have[r] = true
	}

	res.MissingRoles = missing(have, RequiredRoles)
	res.MissingTeams = missing(have, TeamsRoles)
	res.ReadOnly = len(missing(have, RestoreRoles)) > 0

	var p page[User]
	if err := c.get(ctx, GraphBase+"/users?$top=1&$select=id,displayName,userPrincipalName", &p); err != nil {
		res.Message = "signed in, but reading users failed: " + err.Error()
		return res
	}

	if len(p.Value) > 0 {
		res.SampleUser = p.Value[0].UPN
	}

	res.OK = true
	res.Message = "signed in and read users"

	if len(res.MissingRoles) > 0 {
		res.Message += fmt.Sprintf("; %d permission(s) needed for backups are missing", len(res.MissingRoles))
	}

	if res.ReadOnly {
		res.Message += "; read-only app: backups and export to files work, restore into the tenant is off"
	}

	return res
}

type User struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Mail        string `json:"mail"`
	UPN         string `json:"userPrincipalName"`
	Enabled     *bool  `json:"accountEnabled"`
	UserType    string `json:"userType"`
}

type Site struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Name        string `json:"name"`
	WebURL      string `json:"webUrl"`
}

type Group struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"displayName"`
	Mail        string   `json:"mail"`
	Options     []string `json:"resourceProvisioningOptions"`
}

func (c *Client) Users(ctx context.Context) ([]User, error) {
	return getAll[User](ctx, c, GraphBase+"/users?$top=999&$select=id,displayName,mail,userPrincipalName,accountEnabled,userType")
}

func (c *Client) Sites(ctx context.Context) ([]Site, error) {
	sites, err := getAll[Site](ctx, c, GraphBase+"/sites/getAllSites?$top=999&$select=id,displayName,name,webUrl")
	if err == nil {
		return sites, nil
	}

	// Fall back to search, which works with narrower permissions.
	sites2, err2 := getAll[Site](ctx, c, GraphBase+"/sites?search=*&$select=id,displayName,name,webUrl")
	if err2 != nil {
		return nil, errors.Join(err, err2)
	}

	return sites2, nil
}

func (c *Client) Groups(ctx context.Context) ([]Group, error) {
	return getAll[Group](ctx, c, GraphBase+
		"/groups?$top=999&$filter="+url.QueryEscape("groupTypes/any(c:c eq 'Unified')")+
		"&$select=id,displayName,mail,resourceProvisioningOptions&$count=true")
}
