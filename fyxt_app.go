package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

// fyxtApp talks to FYXT's app API (thomasduke.apifyxt.com), not the open API.
// POST /v1/job on the open API overwrites existing jobs. The app API assigns
// the id itself. The head-id check below is the same tripwire as `fyxt wo create`:
// if a create comes back with an id that already existed, stop.
const (
	fyxtAuthURL    = "https://account.fyxt.com/auth/realms/friedman-realm/protocol/openid-connect/token"
	fyxtAppDefault = "https://thomasduke.apifyxt.com"
	fyxtWebDefault = "https://thomasduke.fyxt.com"
	// Shipped in FYXT's own web app as x-secret-key. Not a per-tenant secret.
	fyxtSecretDefault = "9SkRULOGmNEXIvAw1Mep8DdmMvWmHTIJ"

	fyxtCategoryOther    = "d7de984c-7cf2-4aa6-8044-bd763e6040ad"
	fyxtServiceInspect   = "581ff3e4-d632-4799-94f6-89e4087e0cea"
	fyxtStageCancelled   = "5d8b6cf5-aa92-4198-8e5a-5a30223596b3"
)

var fyxtPriorityID = map[string]string{
	"Low":       "13726b1e-d504-404c-8ccc-af8ef58d9a8c",
	"Medium":    "12dd511e-c9e6-41af-8023-a4b06fa538dc",
	"High":      "92fb6de5-eaa9-47bb-8c7b-6d27c0d3f6fb",
	"Emergency": "33f9d435-e75b-40a7-a7ab-8bfd607e1765",
}

// fyxtAppClient creates work orders through the app API.
type fyxtAppClient struct {
	baseURL string
	webURL  string
	user    string
	pass    string
	secret  string
	http    *http.Client

	mu    sync.Mutex
	token string
	exp   time.Time
}

func newFyxtAppFromEnv() *fyxtAppClient {
	base := os.Getenv("FYXT_APP_API")
	if base == "" {
		base = fyxtAppDefault
	}
	secret := os.Getenv("FYXT_SECRET_KEY")
	if secret == "" {
		secret = fyxtSecretDefault
	}
	return &fyxtAppClient{
		baseURL: base,
		webURL:  fyxtWebDefault,
		user:    os.Getenv("FYXT_WEB_USER"),
		pass:    os.Getenv("FYXT_WEB_PASS"),
		secret:  secret,
		http:    &http.Client{Timeout: 45 * time.Second},
	}
}

func (c *fyxtAppClient) enabled() bool {
	return c != nil && c.user != "" && c.pass != ""
}

func (c *fyxtAppClient) jobURL(id int) string {
	return fmt.Sprintf("%s/pm/job/%d", c.webURL, id)
}

type fyxtAppJob struct {
	PropertyID  string
	Title       string
	Description string
	Priority    string // Low, Medium, High, Emergency
	TargetDate  string // YYYY-MM-DD; empty means a week out
	Address     string
	Location    string
	InUnit      bool
}

func (c *fyxtAppClient) CreateJob(ctx context.Context, job fyxtAppJob) (int, error) {
	if !c.enabled() {
		return 0, fmt.Errorf("FYXT app API login is not configured")
	}
	pri, ok := fyxtPriorityID[job.Priority]
	if !ok {
		return 0, fmt.Errorf("invalid priority %q", job.Priority)
	}
	due := job.TargetDate
	if due == "" {
		due = time.Now().AddDate(0, 0, 7).Format("2006-01-02")
	}
	reqType := "Common Area"
	if job.InUnit {
		reqType = "In Unit"
	}
	kind := "Regular"
	if job.Priority == "Emergency" {
		kind = "Emergency"
	}
	category := os.Getenv("FYXT_DEFAULT_CATEGORY_ID")
	if category == "" {
		category = fyxtCategoryOther
	}
	service := os.Getenv("FYXT_SERVICE_TYPE_ID")
	if service == "" {
		service = fyxtServiceInspect
	}
	payload := map[string]any{
		"type":             kind,
		"request_type":     reqType,
		"property":         job.PropertyID,
		"category":         category,
		"service_type":     service,
		"priority":         pri,
		"target_date":      due,
		"issue_type":       job.Title,
		"description":      job.Description,
		"responsible":      "Manager",
		"source":           "In System",
		"skip_site_visit":  true,
		"skip_bid":         true,
		"notify_tenant":     false,
		"tenant_notify_job": false,
		"address":           job.Address,
		"location":          job.Location,
	}
	if job.Location == "" {
		payload["location"] = "DukeCam inspection"
	}

	preMax, err := c.headID(ctx)
	if err != nil {
		return 0, err
	}
	var created struct {
		ID int `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/jobs/", payload, &created); err != nil {
		return 0, err
	}
	if created.ID == 0 {
		return 0, fmt.Errorf("fyxt app API returned a job with no id")
	}
	if created.ID <= preMax {
		return created.ID, fmt.Errorf("COLLISION ALARM: create returned job #%d but #%d already existed — do not create more jobs", created.ID, preMax)
	}
	return created.ID, nil
}

func (c *fyxtAppClient) headID(ctx context.Context) (int, error) {
	var page struct {
		Results []struct {
			ID int `json:"id"`
		} `json:"results"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/jobs/?page=1&limit=1&ordering=-id", nil, &page); err != nil {
		return 0, fmt.Errorf("fyxt app API: read current head id: %w", err)
	}
	if len(page.Results) == 0 {
		return 0, fmt.Errorf("fyxt app API: job list was empty, refusing to create")
	}
	return page.Results[0].ID, nil
}

func (c *fyxtAppClient) CancelJob(ctx context.Context, id int, reason string) error {
	body := map[string]string{"stage": fyxtStageCancelled, "reason": reason}
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/v1/jobs/%d/", id), body, nil)
}

func (c *fyxtAppClient) do(ctx context.Context, method, path string, body, out any) error {
	tok, err := c.accessToken(ctx)
	if err != nil {
		return err
	}
	return c.doOnce(ctx, method, path, body, out, tok, true)
}

func (c *fyxtAppClient) doOnce(ctx context.Context, method, path string, body, out any, tok string, retry bool) error {
	var buf io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		buf = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, buf)
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "Bearer "+tok)
	req.Header.Set("x-secret-key", c.secret)
	req.Header.Set("x-schema", "thomasduke")
	req.Header.Set("x-tenant-id", "thomasduke")
	req.Header.Set("accept", "application/json")
	req.Header.Set("origin", fyxtWebDefault)
	req.Header.Set("referer", fyxtWebDefault+"/")
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("fyxt app API %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized && retry {
		tok, err = c.accessTokenForce(ctx)
		if err != nil {
			return err
		}
		return c.doOnce(ctx, method, path, body, out, tok, false)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fyxt app API %s %s -> HTTP %d: %s", method, path, resp.StatusCode, truncate(string(raw), 300))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("fyxt app API decode: %w", err)
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (c *fyxtAppClient) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Add(5*time.Minute).Before(c.exp) {
		return c.token, nil
	}
	return c.fetchToken(ctx)
}

func (c *fyxtAppClient) accessTokenForce(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = ""
	return c.fetchToken(ctx)
}

func (c *fyxtAppClient) fetchToken(ctx context.Context) (string, error) {
	form := url.Values{
		"client_id":  {"fyxt"},
		"grant_type": {"password"},
		"username":   {c.user},
		"password":   {c.pass},
		"scope":      {"openid login-scope profile email"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fyxtAuthURL, bytes.NewBufferString(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("fyxt login: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fyxt login HTTP %d", resp.StatusCode)
	}
	var d struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &d); err != nil || d.AccessToken == "" {
		return "", fmt.Errorf("fyxt login: no token")
	}
	if d.ExpiresIn == 0 {
		d.ExpiresIn = 259200
	}
	c.token = d.AccessToken
	c.exp = time.Now().Add(time.Duration(d.ExpiresIn) * time.Second)
	return c.token, nil
}
