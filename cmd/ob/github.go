package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/engine"
	"github.com/labstack/onebox/internal/ghdeploy"
	"github.com/labstack/onebox/internal/journal"
	"github.com/labstack/onebox/internal/onebox"
)

// githubAPIBase is the API the reports go to. A variable so tests can point it
// at a fake.
var githubAPIBase = ghdeploy.DefaultBaseURL

// githubReport is the GitHub side of one deploy, rollback, resume or abort. It is fail-open
// like notifications: every problem is a stderr warning and never the verb's
// result. A nil report does nothing.
type githubReport struct {
	reporter *ghdeploy.Reporter
	kind     onebox.OperationKind
	meta     ghdeploy.Meta
	commits  map[string]string

	once    sync.Once
	pending *ghdeploy.Pending
}

func githubWarn(message string) {
	fmt.Fprintf(os.Stderr, "warn: github: %s\n", message)
}

// newGitHubReport prepares a report for a deploy, rollback, resume or abort when the project
// names a GitHub repository. Other verbs, and projects without a github block,
// get nil. The token is found only when there is something to report, and off
// the operation's own path.
func newGitHubReport(cfg *app.Resolved, g *globalFlags, request onebox.ExecuteRequest) *githubReport {
	if cfg == nil || cfg.GitHub == nil {
		return nil
	}
	switch request.Kind {
	case onebox.KindDeploy, onebox.KindRollback, onebox.KindResume, onebox.KindAbort:
	default:
		return nil
	}
	tokenEnv := cfg.GitHub.TokenEnv
	baseURL := githubAPIBase
	if cfg.GitHub.APIURL != "" {
		baseURL = cfg.GitHub.APIURL
	}
	report := &githubReport{
		kind: request.Kind,
		meta: ghdeploy.Meta{
			Operator: journal.DefaultOperator(),
			Runner:   onebox.CurrentRunnerProvenance().Version,
		},
		reporter: &ghdeploy.Reporter{
			Client: &ghdeploy.Client{
				BaseURL: baseURL, Repository: cfg.GitHub.Repository,
				TokenSource: func(ctx context.Context) (string, error) {
					return ghdeploy.ResolveToken(ctx, tokenEnv, cfg.GitHub.APIURL)
				},
			},
			Environment: g.Env,
			App:         cfg.Name,
			Warn:        githubWarn,
		},
	}
	if request.Kind == onebox.KindDeploy && request.Plan != nil {
		report.commits = request.Plan.Artifact.SourceCommits
		report.meta.ReleaseID = request.Plan.Operation.ReleaseID
		report.meta.Description = "ob deploy " + report.meta.ReleaseID
	}
	return report
}

// events wraps an operation's event sink. A deploy is reported from the
// engine's release event, which follows the journal's deploy start: by then
// the lock, preconditions and preflight have passed and a no-op has returned,
// so a deploy refused before it touched the host is never announced. The sink
// is synchronous, so the report is only started here.
func (r *githubReport) events(ctx context.Context, next onebox.EventSink) onebox.EventSink {
	if r == nil || r.kind != onebox.KindDeploy {
		return next
	}
	return func(event onebox.OperationEvent) {
		if next != nil {
			next(event)
		}
		if event.Kind == onebox.KindDeploy && event.Phase == "release" {
			r.once.Do(func() {
				if len(r.commits) == 0 {
					githubWarn("not reported: the plan names no commit; push and plan from a clean checkout of the repository, or label the images with org.opencontainers.image.source and org.opencontainers.image.revision")
					return
				}
				r.pending = r.reporter.Start(context.WithoutCancel(ctx), r.commits, r.meta)
			})
		}
	}
}

// finish posts the outcome. A deploy's deployments get their final status; a
// rollback is recorded now, because the commits it restores are known only
// once it has resolved its target under the lock.
func (r *githubReport) finish(ctx context.Context, result onebox.OperationResult, err error) {
	if r == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	switch r.kind {
	case onebox.KindDeploy:
		if r.pending == nil {
			return
		}
		state, description := deployOutcome(r.meta.ReleaseID, err)
		r.pending.Finish(ctx, state, description)
	case onebox.KindRollback:
		if err != nil || result.ReleaseID == "" {
			return
		}
		if len(result.SourceCommits) == 0 {
			githubWarn("not reported: release " + result.ReleaseID + " recorded no commits; it was deployed before GitHub reporting was configured")
			return
		}
		meta := r.meta
		meta.ReleaseID = result.ReleaseID
		meta.Description = "ob rollback to " + result.ReleaseID
		r.reporter.Record(ctx, result.SourceCommits, meta, ghdeploy.StateSuccess)
	case onebox.KindResume:
		// The interrupted deploy's deployments get the outcome it finally
		// had; one that is now serving is put on record even when the
		// interrupted run never reached GitHub. A release that recorded no
		// commits was not reported to begin with, and stays quiet.
		if len(result.SourceCommits) == 0 || result.EvidenceID == "" {
			return
		}
		meta := r.meta
		meta.ReleaseID = result.EvidenceID
		state, description := deployOutcome(result.EvidenceID, err)
		meta.Description = "ob resume: " + description
		r.reporter.Conclude(ctx, result.SourceCommits, meta, state, err == nil)
	case onebox.KindAbort:
		if err != nil || len(result.SourceCommits) == 0 || result.EvidenceID == "" {
			return
		}
		meta := r.meta
		meta.ReleaseID = result.EvidenceID
		meta.Description = "ob abort reverted " + result.EvidenceID
		r.reporter.Conclude(ctx, result.SourceCommits, meta, ghdeploy.StateFailure, false)
	}
}

// deployOutcome maps a deploy's result to a deployment status. A failure
// after activation leaves the release serving, which GitHub's failure would
// deny, and an interrupted deploy did not fail on its own terms: both are
// errors.
func deployOutcome(releaseID string, err error) (state, description string) {
	var postActivation *engine.PostActivationFailedError
	switch {
	case err == nil:
		return ghdeploy.StateSuccess, "ob deploy " + releaseID + " succeeded"
	case errors.As(err, &postActivation):
		return ghdeploy.StateError, releaseID + " is serving, but the work after activation did not finish"
	case errors.Is(err, context.Canceled):
		return ghdeploy.StateError, "ob deploy " + releaseID + " was interrupted; inspect with ob status"
	default:
		return ghdeploy.StateFailure, "ob deploy " + releaseID + " failed; inspect trusted local diagnostics"
	}
}

// executeAndReport runs one canonical operation and reports its outcome to
// notifications and GitHub. Both deploy paths and every other mutation share
// it, so no verb reports differently from another.
func executeAndReport(ctx context.Context, svc *onebox.Service, cfg *app.Resolved, g *globalFlags, request onebox.ExecuteRequest, verb string) (onebox.OperationResult, error) {
	report := newGitHubReport(cfg, g, request)
	request.Events = report.events(ctx, request.Events)
	result, err := svc.Execute(ctx, request)
	// Each reporter is bounded on its own; run together, a dead receiver of
	// either costs one bound, not the two added.
	var wg sync.WaitGroup
	wg.Go(func() { notifyOperationOutcome(ctx, cfg, g, verb, result, err) })
	wg.Go(func() { report.finish(ctx, result, err) })
	wg.Wait()
	return result, err
}
