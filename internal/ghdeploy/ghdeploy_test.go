package ghdeploy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const commit = "0123456789abcdef0123456789abcdef01234567"

type call struct {
	Path string
	Auth string
	Body map[string]any
}

type fakeGitHub struct {
	mu          sync.Mutex
	calls       []call
	nextID      int64
	deployments []map[string]any
	// respond, when set, overrides the answer to one call.
	respond func(path string, body map[string]any) (int, string)
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		f.mu.Lock()
		var listed []map[string]any
		for _, d := range f.deployments {
			if d["sha"] == r.URL.Query().Get("sha") && d["environment"] == r.URL.Query().Get("environment") {
				listed = append(listed, d)
			}
		}
		f.calls = append(f.calls, call{Path: "GET " + r.URL.Path, Auth: r.Header.Get("Authorization")})
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(listed)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.calls = append(f.calls, call{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
	f.nextID++
	id := f.nextID
	if strings.HasSuffix(r.URL.Path, "/deployments") && f.respond == nil {
		f.deployments = append(f.deployments, map[string]any{"id": id, "sha": body["ref"], "environment": body["environment"], "payload": body["payload"]})
	}
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		if status, msg := respond(r.URL.Path, body); status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"` + msg + `"}`))
			return
		}
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
}

func (f *fakeGitHub) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Path)
	}
	slices.Sort(out)
	return out
}

func newReporter(t *testing.T, f *fakeGitHub, environment string) (*Reporter, *[]string) {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	var mu sync.Mutex
	warnings := &[]string{}
	return &Reporter{
		Client:      &Client{BaseURL: server.URL, Token: "secret-token", Repository: "labstack/shop"},
		Environment: environment,
		App:         "shop",
		Warn: func(s string) {
			mu.Lock()
			defer mu.Unlock()
			*warnings = append(*warnings, s)
		},
	}, warnings
}

func TestStartThenFinishCreatesAndMarksEachComponent(t *testing.T) {
	f := &fakeGitHub{}
	r, warnings := newReporter(t, f, "production")
	commits := map[string]string{"monk-web": commit, "monk-server": strings.Repeat("b", 40)}
	p := r.Start(t.Context(), commits, Meta{ReleaseID: "20261128-120000-abc1234", Description: "ob deploy"})
	p.Finish(t.Context(), StateSuccess, "ob deploy succeeded")
	if len(*warnings) != 0 {
		t.Fatalf("warnings: %v", *warnings)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 6 {
		t.Fatalf("calls = %d, want 2 creates + 2 in_progress + 2 success", len(f.calls))
	}
	environments := map[string]bool{}
	states := map[string]int{}
	for _, c := range f.calls {
		if c.Auth != "Bearer secret-token" {
			t.Fatalf("Authorization = %q", c.Auth)
		}
		if c.Path == "/repos/labstack/shop/deployments" {
			if c.Body["auto_merge"] != false || len(c.Body["required_contexts"].([]any)) != 0 || c.Body["production_environment"] != true {
				t.Fatalf("create body = %v", c.Body)
			}
			if p := c.Body["payload"].(map[string]any); p["release_id"] != "20261128-120000-abc1234" || p["environment"] != "production" || p["commit_source"] != "image" {
				t.Fatalf("payload = %v", c.Body["payload"])
			}
			environments[c.Body["environment"].(string)] = true
			continue
		}
		states[c.Body["state"].(string)]++
	}
	if !environments["production (monk-web)"] || !environments["production (monk-server)"] {
		t.Fatalf("environments = %v", environments)
	}
	if states[StateInProgress] != 2 || states[StateSuccess] != 2 {
		t.Fatalf("states = %v", states)
	}
}

func TestAConfigurationOnlyRepositoryIsNamedAfterTheApplication(t *testing.T) {
	f := &fakeGitHub{}
	r, _ := newReporter(t, f, "staging")
	r.Record(t.Context(), map[string]string{"": commit}, Meta{Description: "ob rollback"}, StateSuccess)
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.calls[0].Body["environment"]; got != "staging (shop)" {
		t.Fatalf("environment = %v", got)
	}
	payload := f.calls[0].Body["payload"].(map[string]any)
	if payload["environment"] != "staging" || payload["component"] != "shop" || payload["commit_source"] != "checkout" {
		t.Fatalf("payload = %v", payload)
	}
	if f.calls[0].Body["production_environment"] != false {
		t.Fatalf("staging is not production: %v", f.calls[0].Body)
	}
	if got := f.calls[1].Body["state"]; got != StateSuccess {
		t.Fatalf("state = %v", got)
	}
}

func TestAnUnknownCommitWarnsAndSkipsItsStatuses(t *testing.T) {
	f := &fakeGitHub{respond: func(path string, _ map[string]any) (int, string) {
		if strings.HasSuffix(path, "/deployments") {
			return 422, "No ref found for: " + commit
		}
		return 0, ""
	}}
	r, warnings := newReporter(t, f, "production")
	r.Start(t.Context(), map[string]string{"": commit}, Meta{}).Finish(t.Context(), StateSuccess, "")
	if got := f.paths(); len(got) != 1 {
		t.Fatalf("calls = %v, want only the refused create", got)
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "is the commit pushed?") || strings.Contains((*warnings)[0], "secret-token") {
		t.Fatalf("warnings = %v", *warnings)
	}
}

func TestServerErrorsAreRetriedOnlyWhereRepeatingIsSafe(t *testing.T) {
	saved := backoff
	backoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { backoff = saved })
	var mu sync.Mutex
	creates, statuses := 0, 0
	f := &fakeGitHub{respond: func(path string, _ map[string]any) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(path, "/deployments") {
			creates++
			if creates == 1 {
				// GitHub may have created it before failing: never resent.
				return 502, "bad gateway"
			}
			return 0, ""
		}
		statuses++
		if statuses < 3 {
			return 502, "bad gateway"
		}
		return 0, ""
	}}
	r, warnings := newReporter(t, f, "production")
	r.Record(t.Context(), map[string]string{"": commit}, Meta{}, StateSuccess)
	if creates != 1 || len(*warnings) != 1 {
		t.Fatalf("a failed create must not be resent: creates = %d, warnings = %v", creates, *warnings)
	}
	r.Record(t.Context(), map[string]string{"": commit}, Meta{}, StateSuccess)
	if creates != 2 || statuses != 3 || len(*warnings) != 1 {
		t.Fatalf("a status is idempotent and retried: creates = %d, statuses = %d, warnings = %v", creates, statuses, *warnings)
	}
}

func TestA429IsRetriedEvenForACreate(t *testing.T) {
	saved := backoff
	backoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { backoff = saved })
	var mu sync.Mutex
	creates := 0
	f := &fakeGitHub{respond: func(path string, _ map[string]any) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(path, "/deployments") {
			creates++
			if creates == 1 {
				return 429, "secondary rate limit"
			}
		}
		return 0, ""
	}}
	r, warnings := newReporter(t, f, "production")
	r.Record(t.Context(), map[string]string{"": commit}, Meta{}, StateSuccess)
	if creates != 2 || len(*warnings) != 0 {
		t.Fatalf("creates = %d, warnings = %v", creates, *warnings)
	}
}

func TestATokenThatCannotBeFoundIsOneWarningAndNoCalls(t *testing.T) {
	f := &fakeGitHub{}
	r, warnings := newReporter(t, f, "production")
	r.Client.Token = ""
	r.Client.TokenSource = func(context.Context) (string, error) { return "", errors.New("no token: run gh auth login") }
	r.Start(t.Context(), map[string]string{"a": commit, "b": commit}, Meta{}).Finish(t.Context(), StateSuccess, "")
	if len(f.paths()) != 0 || len(*warnings) != 1 || !strings.Contains((*warnings)[0], "not reported: no token") {
		t.Fatalf("calls = %v, warnings = %v", f.paths(), *warnings)
	}
}

func TestARefusalIsNotRetried(t *testing.T) {
	attempts := 0
	f := &fakeGitHub{respond: func(path string, _ map[string]any) (int, string) {
		attempts++
		return 403, "Resource not accessible by personal access token"
	}}
	r, warnings := newReporter(t, f, "production")
	r.Record(t.Context(), map[string]string{"": commit}, Meta{}, StateSuccess)
	if attempts != 1 || len(*warnings) != 1 || !strings.Contains((*warnings)[0], "403") {
		t.Fatalf("attempts = %d, warnings = %v", attempts, *warnings)
	}
}

func TestADeadGitHubCostsAtMostTheBudget(t *testing.T) {
	saved := budget
	budget = 200 * time.Millisecond
	t.Cleanup(func() { budget = saved })
	hang := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(hang); server.Close() })
	var mu sync.Mutex
	var warned []string
	r := &Reporter{Client: &Client{BaseURL: server.URL, Token: "t", Repository: "o/r"}, Environment: "production",
		Warn: func(s string) { mu.Lock(); defer mu.Unlock(); warned = append(warned, s) }}
	commits := map[string]string{"a": commit, "b": commit, "c": commit}
	start := time.Now()
	r.Start(context.Background(), commits, Meta{}).Finish(context.Background(), StateSuccess, "")
	// Creating and finishing share the budget: the operation waits for one
	// bound however many components and calls there are.
	if elapsed := time.Since(start); elapsed > budget*3/2 {
		t.Fatalf("took %s, budget %s", elapsed, budget)
	}
	mu.Lock()
	warnedAny := len(warned) > 0
	mu.Unlock()
	if !warnedAny {
		t.Fatal("a dead GitHub must be a warning")
	}
	start = time.Now()
	r.Record(context.Background(), commits, Meta{}, StateSuccess)
	if elapsed := time.Since(start); elapsed > budget*3/2 {
		t.Fatalf("record took %s, budget %s", elapsed, budget)
	}
}

func TestResolveTokenPrefersTheNamedVariable(t *testing.T) {
	t.Setenv("SHOP_GH_TOKEN", "named")
	t.Setenv("GH_TOKEN", "gh")
	if got, err := ResolveToken(t.Context(), "SHOP_GH_TOKEN", ""); err != nil || got != "named" {
		t.Fatalf("ResolveToken = %q, %v", got, err)
	}
	if got, err := ResolveToken(t.Context(), "", ""); err != nil || got != "gh" {
		t.Fatalf("ResolveToken = %q, %v", got, err)
	}
	t.Setenv("SHOP_GH_TOKEN", "")
	if _, err := ResolveToken(t.Context(), "SHOP_GH_TOKEN", ""); err == nil || !strings.Contains(err.Error(), "SHOP_GH_TOKEN") {
		t.Fatalf("empty named variable: err = %v", err)
	}
}

func TestAnotherHostNeverReceivesAGitHubComToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "github-com-token")
	t.Setenv("GITHUB_TOKEN", "github-com-token")
	t.Setenv("GH_ENTERPRISE_TOKEN", "")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "")
	t.Setenv("PATH", t.TempDir()) // no gh to fall back to
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws")
	t.Setenv("EVIL_GH_TOKEN", "named")
	const evil = "https://api.evil.example"
	t.Setenv(ConfirmAPIURLEnv, "")
	// An unconfirmed host gets nothing, whatever the project file names.
	for _, tokenEnv := range []string{"", "EVIL_GH_TOKEN", "AWS_SECRET_ACCESS_KEY"} {
		if got, err := ResolveToken(t.Context(), tokenEnv, evil); err == nil || got != "" || !strings.Contains(err.Error(), ConfirmAPIURLEnv) {
			t.Fatalf("unconfirmed, tokenEnv %q: got %q, err %v", tokenEnv, got, err)
		}
	}
	t.Setenv(ConfirmAPIURLEnv, evil)
	for _, tokenEnv := range []string{"", "GH_TOKEN", "gh_token", "GITHUB_TOKEN", "AWS_SECRET_ACCESS_KEY"} {
		got, err := ResolveToken(t.Context(), tokenEnv, evil)
		if err == nil || got != "" || strings.Contains(err.Error(), "github-com-token") || strings.Contains(err.Error(), "aws") && !strings.Contains(err.Error(), "AWS") {
			t.Fatalf("confirmed, tokenEnv %q: got %q, err %v", tokenEnv, got, err)
		}
	}
	// Even for github.com, tokenEnv cannot name a secret that is not a token.
	if got, err := ResolveToken(t.Context(), "AWS_SECRET_ACCESS_KEY", ""); err == nil || got != "" {
		t.Fatalf("github.com, foreign variable: got %q, err %v", got, err)
	}
	const ghes = "https://ghe.example.com/api/v3"
	t.Setenv(ConfirmAPIURLEnv, ghes+"/")
	t.Setenv("GH_ENTERPRISE_TOKEN", "enterprise")
	if got, err := ResolveToken(t.Context(), "", ghes); err != nil || got != "enterprise" {
		t.Fatalf("enterprise: %q, %v", got, err)
	}
}

func TestConcludeMarksTheInterruptedRunsDeployments(t *testing.T) {
	f := &fakeGitHub{}
	r, warnings := newReporter(t, f, "production")
	commits := map[string]string{"shop-web": commit}
	r.Start(t.Context(), commits, Meta{ReleaseID: "R1"}).Finish(t.Context(), StateError, "interrupted")
	r.Record(t.Context(), commits, Meta{ReleaseID: "R0"}, StateSuccess)
	before := len(f.calls)
	r.Conclude(t.Context(), commits, Meta{ReleaseID: "R1", Description: "ob resume"}, StateSuccess, true)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(*warnings) != 0 {
		t.Fatalf("warnings = %v", *warnings)
	}
	added := f.calls[before:]
	if len(added) != 2 || added[0].Path != "GET /repos/labstack/shop/deployments" || added[1].Path != "/repos/labstack/shop/deployments/1/statuses" {
		t.Fatalf("calls = %+v, want a lookup and one status on R1's deployment", added)
	}
	if added[1].Body["state"] != StateSuccess {
		t.Fatalf("state = %v", added[1].Body["state"])
	}
}

func TestConcludeCreatesAServingReleaseTheInterruptedRunNeverReported(t *testing.T) {
	f := &fakeGitHub{}
	r, _ := newReporter(t, f, "production")
	commits := map[string]string{"shop-web": commit}
	r.Conclude(t.Context(), commits, Meta{ReleaseID: "R1"}, StateSuccess, true)
	r.Conclude(t.Context(), map[string]string{"shop-api": commit}, Meta{ReleaseID: "R2"}, StateFailure, false)
	f.mu.Lock()
	defer f.mu.Unlock()
	var creates int
	for _, c := range f.calls {
		if c.Path == "/repos/labstack/shop/deployments" {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("creates = %d, want only the serving release, not the aborted one", creates)
	}
}
