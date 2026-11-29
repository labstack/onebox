package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/engine"
	"github.com/labstack/onebox/internal/ghdeploy"
	"github.com/labstack/onebox/internal/onebox"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

type recordedCall struct {
	Path string
	Body map[string]any
}

func fakeGitHubAPI(t *testing.T) *[]recordedCall {
	t.Helper()
	var mu sync.Mutex
	calls := &[]recordedCall{}
	id := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			mu.Lock()
			*calls = append(*calls, recordedCall{Path: "GET " + r.URL.Path})
			mu.Unlock()
			_, _ = w.Write([]byte(`[]`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		*calls = append(*calls, recordedCall{Path: r.URL.Path, Body: body})
		id++
		next := id
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":%d}`, next)
	}))
	t.Cleanup(server.Close)
	saved := githubAPIBase
	githubAPIBase = server.URL
	t.Cleanup(func() { githubAPIBase = saved })
	t.Setenv("ONEBOX_TEST_GH_TOKEN", "token")
	return calls
}

func githubConfig() *app.Resolved {
	cfg := &app.Resolved{Spec: &app.Spec{}}
	cfg.Name = "shop"
	cfg.GitHub = &app.GitHub{Repository: "labstack/shop", TokenEnv: "ONEBOX_TEST_GH_TOKEN"}
	return cfg
}

func deployRequest(commits map[string]string) onebox.ExecuteRequest {
	plan := &onebox.DeployPlan{}
	plan.Operation.ReleaseID = "20261128-120000-0123456"
	plan.Artifact.SourceCommits = commits
	return onebox.ExecuteRequest{Kind: onebox.KindDeploy, Plan: plan}
}

func TestADeployIsReportedFromItsFirstExecuteEvent(t *testing.T) {
	calls := fakeGitHubAPI(t)
	report := newGitHubReport(githubConfig(), &globalFlags{Env: "production"}, deployRequest(map[string]string{"": testCommit}))
	var seen []string
	sink := report.events(t.Context(), func(e onebox.OperationEvent) { seen = append(seen, e.Phase) })
	for _, phase := range []string{"operation", "stage", "execute", "release", "release"} {
		sink(onebox.OperationEvent{Kind: onebox.KindDeploy, Phase: phase})
	}
	if len(seen) != 5 {
		t.Fatalf("the wrapped sink must see every event, saw %v", seen)
	}
	report.finish(t.Context(), onebox.OperationResult{}, nil)
	if len(*calls) != 3 {
		t.Fatalf("calls = %+v, want one create, in_progress and success", *calls)
	}
	if got := (*calls)[0].Body["ref"]; got != testCommit {
		t.Fatalf("ref = %v", got)
	}
	if got := (*calls)[2].Body["state"]; got != ghdeploy.StateSuccess {
		t.Fatalf("final state = %v", got)
	}
}

func TestADeployThatNeverExecutesIsNotReported(t *testing.T) {
	calls := fakeGitHubAPI(t)
	report := newGitHubReport(githubConfig(), &globalFlags{Env: "production"}, deployRequest(map[string]string{"": testCommit}))
	sink := report.events(t.Context(), nil)
	sink(onebox.OperationEvent{Kind: onebox.KindDeploy, Phase: "stage"})
	report.finish(t.Context(), onebox.OperationResult{NoOp: true}, nil)
	if len(*calls) != 0 {
		t.Fatalf("calls = %+v, want none", *calls)
	}
}

func TestADeployWithoutCommitsIsNotReported(t *testing.T) {
	calls := fakeGitHubAPI(t)
	report := newGitHubReport(githubConfig(), &globalFlags{Env: "production"}, deployRequest(nil))
	report.events(t.Context(), nil)(onebox.OperationEvent{Kind: onebox.KindDeploy, Phase: "release"})
	report.finish(t.Context(), onebox.OperationResult{}, errors.New("boom"))
	if len(*calls) != 0 {
		t.Fatalf("calls = %+v, want none", *calls)
	}
}

func TestARollbackRecordsTheRestoredCommits(t *testing.T) {
	calls := fakeGitHubAPI(t)
	report := newGitHubReport(githubConfig(), &globalFlags{Env: "production"}, onebox.ExecuteRequest{Kind: onebox.KindRollback})
	report.finish(t.Context(), onebox.OperationResult{ReleaseID: "prev", SourceCommits: map[string]string{"shop-web": testCommit}}, nil)
	if len(*calls) != 2 {
		t.Fatalf("calls = %+v, want a create and a success", *calls)
	}
	if got := (*calls)[0].Body["environment"]; got != "production (shop-web)" {
		t.Fatalf("environment = %v", got)
	}
	if got := (*calls)[0].Body["payload"].(map[string]any)["release_id"]; got != "prev" {
		t.Fatalf("release_id = %v", got)
	}
	for _, unreported := range []onebox.OperationResult{{ReleaseID: "old"}, {}} {
		report.finish(t.Context(), unreported, nil)
	}
	report.finish(t.Context(), onebox.OperationResult{ReleaseID: "prev", SourceCommits: map[string]string{"": testCommit}}, errors.New("failed"))
	if len(*calls) != 2 {
		t.Fatalf("calls = %+v, want nothing more", *calls)
	}
}

func TestAResumeConcludesAndAnAbortFailsTheInterruptedDeploy(t *testing.T) {
	calls := fakeGitHubAPI(t)
	for _, tc := range []struct {
		kind  onebox.OperationKind
		state string
	}{{onebox.KindResume, ghdeploy.StateSuccess}, {onebox.KindAbort, ghdeploy.StateFailure}} {
		*calls = nil
		report := newGitHubReport(githubConfig(), &globalFlags{Env: "production"}, onebox.ExecuteRequest{Kind: tc.kind})
		report.finish(t.Context(), onebox.OperationResult{EvidenceID: "R1", SourceCommits: map[string]string{"shop-web": testCommit}}, nil)
		if len(*calls) == 0 || (*calls)[0].Path != "/repos/labstack/shop/deployments" && !strings.HasPrefix((*calls)[0].Path, "GET") {
			t.Fatalf("%s: calls = %+v", tc.kind, *calls)
		}
		last := (*calls)[len(*calls)-1]
		if tc.kind == onebox.KindResume && last.Body["state"] != tc.state {
			t.Fatalf("%s: final state = %v, want %s", tc.kind, last.Body["state"], tc.state)
		}
	}
	*calls = nil
	report := newGitHubReport(githubConfig(), &globalFlags{Env: "production"}, onebox.ExecuteRequest{Kind: onebox.KindResume})
	report.finish(t.Context(), onebox.OperationResult{EvidenceID: "R1"}, nil)
	if len(*calls) != 0 {
		t.Fatalf("a release without recorded commits is not reported: %+v", *calls)
	}
}

func TestOnlyReleaseOperationsReport(t *testing.T) {
	for _, kind := range []onebox.OperationKind{onebox.KindJobRun, onebox.KindSecretsPush, onebox.KindBootstrap} {
		if newGitHubReport(githubConfig(), &globalFlags{Env: "production"}, onebox.ExecuteRequest{Kind: kind}) != nil {
			t.Fatalf("%s must not report", kind)
		}
	}
	if newGitHubReport(&app.Resolved{Spec: &app.Spec{}}, &globalFlags{Env: "production"}, deployRequest(nil)) != nil {
		t.Fatal("a project without a github block must not report")
	}
}

func TestDeployOutcomeStates(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ghdeploy.StateSuccess},
		{errors.New("verify failed"), ghdeploy.StateFailure},
		{fmt.Errorf("deploy: %w", context.Canceled), ghdeploy.StateError},
		{&engine.PostActivationFailedError{ReleaseID: "r", Err: errors.New("x")}, ghdeploy.StateError},
	} {
		if got, _ := deployOutcome("r", tc.err); got != tc.want {
			t.Fatalf("deployOutcome(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}
