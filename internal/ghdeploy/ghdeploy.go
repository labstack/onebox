// Package ghdeploy reports deploys and rollbacks to a GitHub repository's
// deployments, so they show in its Environments tab and reach every tool that
// reads deployment statuses.
//
// It runs where `ob` runs. The token comes from the operator's environment and
// never travels to a host, which is why host-fired work such as scheduled
// jobs does not report.
//
// Fail-open is the contract, as for notifications: every problem is a warning
// for the caller to print, and no GitHub call can fail, block or slow an
// operation beyond Budget. Warnings never carry the token.
package ghdeploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the GitHub REST API.
const DefaultBaseURL = "https://api.github.com"

// apiVersion pins the REST API contract the requests are written against.
const apiVersion = "2022-11-28"

// Attempts and Budget bound one GitHub call, including retries: at most
// Attempts requests, all within Budget. They match signed notifications.
const (
	Attempts = 3
	Budget   = 15 * time.Second
)

// Variables so tests can exercise the bounds without waiting for them.
var (
	attemptTimeout = 5 * time.Second
	budget         = Budget
	backoff        = []time.Duration{500 * time.Millisecond, time.Second}
)

// WebHost is the GitHub host whose repositories an API base URL serves:
// github.com for the public API, SUBDOMAIN.ghe.com for
// https://api.SUBDOMAIN.ghe.com, and the server itself for GitHub Enterprise
// Server's https://HOST/api/v3.
func WebHost(apiURL string) string {
	if apiURL == "" {
		return "github.com"
	}
	u, err := url.Parse(apiURL)
	if err != nil || u.Host == "" {
		return "github.com"
	}
	host := strings.ToLower(u.Host)
	// Only github.com and ghe.com serve their API from an api. subdomain;
	// Enterprise Server serves it under /api/v3 on its own host, whatever
	// that host is called.
	if rest, ok := strings.CutPrefix(host, "api."); ok && (rest == "github.com" || strings.HasSuffix(rest, ".ghe.com")) {
		return rest
	}
	return host
}

// Client calls the GitHub deployments API for one repository.
type Client struct {
	BaseURL    string
	Repository string
	HTTP       *http.Client
	// Token authenticates every request. When it is empty, TokenSource is
	// asked once, on the first request, so finding a token never sits on the
	// path of the operation being reported.
	Token       string
	TokenSource func(context.Context) (string, error)

	tokenOnce sync.Once
	tokenErr  error
}

// token returns the request token, resolving it once.
func (c *Client) token(ctx context.Context) (string, error) {
	c.tokenOnce.Do(func() {
		if c.Token == "" && c.TokenSource != nil {
			c.Token, c.tokenErr = c.TokenSource(ctx)
		}
		if c.tokenErr == nil && c.Token == "" {
			c.tokenErr = errors.New("no token")
		}
	})
	return c.Token, c.tokenErr
}

// Deployment is one deployment to create. Ref is a full commit.
type Deployment struct {
	Ref         string
	Environment string
	Production  bool
	Description string
	Payload     map[string]string
}

// APIError is GitHub refusing a request. Message is GitHub's own message,
// which names the problem and never echoes the token.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("GitHub returned %d", e.Status)
	}
	return fmt.Sprintf("GitHub returned %d: %s", e.Status, e.Message)
}

// CreateDeployment creates a deployment and returns its id. auto_merge is off
// so GitHub never merges the default branch into the ref, and no status
// contexts are required: the operator already chose to deploy this commit,
// and Onebox records that it did rather than second-guessing it.
func (c *Client) CreateDeployment(ctx context.Context, d Deployment) (int64, error) {
	body := map[string]any{
		"ref":                    d.Ref,
		"environment":            d.Environment,
		"auto_merge":             false,
		"required_contexts":      []string{},
		"production_environment": d.Production,
		"transient_environment":  false,
		"description":            truncate(d.Description, 140),
		"task":                   "deploy",
	}
	if len(d.Payload) > 0 {
		body["payload"] = d.Payload
	}
	var created struct {
		ID int64 `json:"id"`
	}
	// Creating is not idempotent: a request GitHub may have accepted is not
	// sent again, or the environment would gain a deployment that never gets
	// a status.
	if err := c.do(ctx, "/repos/"+c.Repository+"/deployments", body, &created, false); err != nil {
		return 0, err
	}
	if created.ID == 0 {
		return 0, errors.New("GitHub created no deployment")
	}
	return created.ID, nil
}

// CreateStatus posts a deployment status: in_progress, success, failure or
// error.
func (c *Client) CreateStatus(ctx context.Context, id int64, state, description string) error {
	body := map[string]any{
		"state":       state,
		"description": truncate(description, 140),
	}
	return c.do(ctx, fmt.Sprintf("/repos/%s/deployments/%d/statuses", c.Repository, id), body, nil, true)
}

// Existing is a deployment as GitHub lists it.
type Existing struct {
	ID      int64             `json:"id"`
	Payload map[string]string `json:"-"`
	Raw     json.RawMessage   `json:"payload"`
}

// ListDeployments lists the newest deployments of a commit to an environment.
func (c *Client) ListDeployments(ctx context.Context, sha, environment string) ([]Existing, error) {
	q := url.Values{"sha": {sha}, "environment": {environment}, "per_page": {"30"}}
	var listed []Existing
	if err := c.send(ctx, http.MethodGet, "/repos/"+c.Repository+"/deployments?"+q.Encode(), nil, &listed, true); err != nil {
		return nil, err
	}
	for i := range listed {
		// A payload Onebox did not write may be any JSON; only an object of
		// strings is Onebox's.
		var payload map[string]string
		if json.Unmarshal(listed[i].Raw, &payload) == nil {
			listed[i].Payload = payload
		}
	}
	return listed, nil
}

// do POSTs with bounded retries. A 429, or a connection that was never made,
// is always retried: GitHub did not act on it. A timeout or 5xx is retried
// only for an idempotent request, because GitHub may have acted before
// failing. Any other refusal will be refused again and is returned at once.
func (c *Client) do(ctx context.Context, path string, body any, out any, idempotent bool) error {
	return c.send(ctx, http.MethodPost, path, body, out, idempotent)
}

// send makes one logical request with the bounded retries described on do.
// A nil body sends none.
func (c *Client) send(ctx context.Context, method, path string, body any, out any, idempotent bool) error {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
	}
	token, err := c.token(ctx)
	if err != nil {
		return err
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var lastErr error
	for attempt := 1; attempt <= Attempts; attempt++ {
		retry, err := c.post(ctx, method, token, path, raw, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if retry == retryIfIdempotent {
			retry = retryIf(idempotent)
		}
		if retry != retryAlways || attempt == Attempts || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff[attempt-1]):
		}
		if ctx.Err() != nil {
			break
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
		return fmt.Errorf("GitHub did not answer within %s: %w", budget, lastErr)
	}
	return lastErr
}

// retryKind says whether a failed attempt may be sent again.
type retryKind int

const (
	retryNever retryKind = iota
	retryAlways
	retryIfIdempotent
)

func retryIf(ok bool) retryKind {
	if ok {
		return retryAlways
	}
	return retryNever
}

func (c *Client) post(ctx context.Context, method, token, path string, body []byte, out any) (retry retryKind, err error) {
	base := strings.TrimSuffix(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return retryNever, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "onebox")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: attemptTimeout}
	}
	res, err := client.Do(req)
	if err != nil {
		// A transport error names the API URL, never the token, which
		// travels only in a header. A failed dial never reached GitHub.
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			return retryAlways, fmt.Errorf("GitHub request failed: %w", err)
		}
		return retryIfIdempotent, fmt.Errorf("GitHub request failed: %w", err)
	}
	defer res.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var refusal struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(payload, &refusal)
		apiErr := &APIError{Status: res.StatusCode, Message: truncate(strings.TrimSpace(refusal.Message), 200)}
		switch {
		case res.StatusCode == http.StatusTooManyRequests,
			// GitHub signals a secondary rate limit with 403 as well; like a
			// 429, the request was not acted on.
			res.StatusCode == http.StatusForbidden && (res.Header.Get("Retry-After") != "" ||
				strings.Contains(strings.ToLower(apiErr.Message), "rate limit")):
			return retryAlways, apiErr
		case res.StatusCode >= 500:
			return retryIfIdempotent, apiErr
		default:
			return retryNever, apiErr
		}
	}
	if out != nil {
		if err := json.Unmarshal(payload, out); err != nil {
			return retryNever, fmt.Errorf("read GitHub response: %w", err)
		}
	}
	return retryNever, nil
}

// TokenEnvPattern is the shape a github.tokenEnv name must have: a GitHub
// token variable, such as SHOP_GH_TOKEN. The project file names the variable,
// so the pattern keeps it from naming some other secret to send.
var TokenEnvPattern = regexp.MustCompile(`^[A-Z0-9_]*(GH|GITHUB)[A-Z0-9_]*TOKEN$`)

// ConfirmAPIURLEnv is the operator's confirmation of a non-default API host.
// The project file names the host, so a token is sent there only when the
// operator's own environment names the same URL.
const ConfirmAPIURLEnv = "ONEBOX_GITHUB_API_URL"

// ResolveToken finds the operator's token for the API at apiURL ("" is
// api.github.com). For github.com it is the variable named by tokenEnv,
// otherwise GH_TOKEN, GITHUB_TOKEN, then `gh auth token`.
//
// Any other host is named by the project file, so it needs the operator's
// confirmation in ONEBOX_GITHUB_API_URL and never receives a github.com
// token: there it is tokenEnv (which may not name GH_TOKEN or GITHUB_TOKEN),
// otherwise GH_ENTERPRISE_TOKEN, GITHUB_ENTERPRISE_TOKEN, then
// `gh auth token --hostname HOST`, which gh answers only with that host's
// token. Errors describe where it looked, never a value.
func ResolveToken(ctx context.Context, tokenEnv, apiURL string) (string, error) {
	host := WebHost(apiURL)
	public := apiURL == "" || strings.TrimSuffix(apiURL, "/") == DefaultBaseURL
	if !public {
		if strings.TrimSuffix(strings.TrimSpace(os.Getenv(ConfirmAPIURLEnv)), "/") != strings.TrimSuffix(apiURL, "/") {
			return "", fmt.Errorf("github.apiUrl %s is set by the project file; confirm it by exporting %s=%s", apiURL, ConfirmAPIURLEnv, apiURL)
		}
	}
	if tokenEnv != "" {
		if !TokenEnvPattern.MatchString(tokenEnv) {
			return "", fmt.Errorf("github.tokenEnv %s is not a GitHub token variable; its name must contain GH or GITHUB and end in TOKEN", tokenEnv)
		}
		if !public && (strings.EqualFold(tokenEnv, "GH_TOKEN") || strings.EqualFold(tokenEnv, "GITHUB_TOKEN")) {
			return "", fmt.Errorf("github.tokenEnv %s holds a github.com token and is never sent to %s; name a variable holding a token for that host", tokenEnv, host)
		}
		if v := strings.TrimSpace(os.Getenv(tokenEnv)); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("token env var %s is empty; export a token with Deployments write access", tokenEnv)
	}
	names := []string{"GH_TOKEN", "GITHUB_TOKEN"}
	if !public {
		names = []string{"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
	}
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	gh := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", host)
	// A helper gh starts can hold stdout open after gh is killed; stop
	// waiting for it shortly after the deadline.
	gh.WaitDelay = time.Second
	out, err := gh.Output()
	if v := strings.TrimSpace(string(out)); err == nil && v != "" {
		return v, nil
	}
	return "", fmt.Errorf("no token for %s: set %s, name one with github.tokenEnv, or run `gh auth login --hostname %s`", host, strings.Join(names, " or "), host)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}
