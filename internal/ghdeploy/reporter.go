package ghdeploy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Deployment states this package posts.
const (
	StateInProgress = "in_progress"
	StateSuccess    = "success"
	StateFailure    = "failure"
	StateError      = "error"
)

// Reporter reports one operation on one Onebox environment.
type Reporter struct {
	Client *Client
	// Environment is the Onebox environment and App the application. A
	// component's GitHub environment is named after both; see
	// EnvironmentName.
	Environment string
	App         string
	// Warn receives each problem. It must be safe to call from several
	// goroutines.
	Warn func(string)
}

// Meta describes the operation for the deployment's description and payload.
type Meta struct {
	ReleaseID   string
	Operator    string
	Runner      string
	Description string
}

// EnvironmentName is the GitHub environment for a component: the Onebox
// environment with the component beside it, such as "production (shop-web)".
// The whole application ("" component, a configuration-only repository) is
// named after the application. Every name carries a component, as Vercel's
// "Production – project" names do, so a project's names never change when it
// adds an image repository; consumers group on the payload's environment and
// component rather than parsing names.
func EnvironmentName(environment, component, app string) string {
	if component == "" {
		component = app
	}
	if component == "" {
		return environment
	}
	return environment + " (" + component + ")"
}

// Pending is a report whose deployments are being created. Finish posts the
// outcome once they exist.
type Pending struct {
	r    *Reporter
	done chan struct{}
	ids  map[string]int64
}

// Start creates a deployment per component and marks each in progress,
// without waiting: the operation it describes must not wait on GitHub.
func (r *Reporter) Start(ctx context.Context, commits map[string]string, meta Meta) *Pending {
	p := &Pending{r: r, done: make(chan struct{}), ids: map[string]int64{}}
	go func() {
		defer close(p.done)
		p.ids = r.create(ctx, commits, meta, StateInProgress)
	}()
	return p
}

// Finish posts state to every deployment Start created. Waiting for Start and
// posting share one Budget, so a dead GitHub delays the end of an operation by
// at most Budget however its calls fail.
func (p *Pending) Finish(ctx context.Context, state, description string) {
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	select {
	case <-p.done:
	case <-ctx.Done():
		p.r.warn("", "the deployment was not created within "+budget.String()+"; its outcome is not reported", nil)
		return
	}
	var wg sync.WaitGroup
	for component, id := range p.ids {
		wg.Go(func() {
			if err := p.r.Client.CreateStatus(ctx, id, state, description); err != nil {
				p.r.warn(component, "could not mark the deployment "+state, err)
			}
		})
	}
	wg.Wait()
}

// Record creates a deployment per component already in its final state, for
// an operation whose commits are known only once it has finished.
func (r *Reporter) Record(ctx context.Context, commits map[string]string, meta Meta, state string) {
	r.create(ctx, commits, meta, state)
}

// Conclude posts state to the deployments an earlier run created for
// meta.ReleaseID, found by commit, environment and the payload's release_id:
// `ob resume` finishing a deploy that was interrupted, or `ob abort`
// reverting it. A component with no such deployment is created in its final
// state when create is true, so a resumed release that is now serving is on
// record even if the interrupted run never reached GitHub.
func (r *Reporter) Conclude(ctx context.Context, commits map[string]string, meta Meta, state string, create bool) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if _, err := r.Client.token(ctx); err != nil {
		if r.Warn != nil {
			r.Warn("not reported: " + err.Error())
		}
		return
	}
	missing := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for component, commit := range commits {
		wg.Go(func() {
			listed, err := r.Client.ListDeployments(ctx, commit, EnvironmentName(r.Environment, component, r.App))
			if err != nil {
				r.warn(component, "could not find the deployment of "+meta.ReleaseID, err)
				return
			}
			found := false
			for _, d := range listed {
				if d.Payload["release_id"] != meta.ReleaseID {
					continue
				}
				found = true
				if err := r.Client.CreateStatus(ctx, d.ID, state, meta.Description); err != nil {
					r.warn(component, "could not mark the deployment "+state, err)
				}
			}
			if !found {
				mu.Lock()
				missing[component] = commit
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if create && len(missing) > 0 && ctx.Err() == nil {
		r.create(ctx, missing, meta, state)
	}
}

func (r *Reporter) create(ctx context.Context, commits map[string]string, meta Meta, state string) map[string]int64 {
	// One Budget for the whole creation, every component and both calls each.
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if _, err := r.Client.token(ctx); err != nil {
		if r.Warn != nil {
			r.Warn("not reported: " + err.Error())
		}
		return nil
	}
	components := make([]string, 0, len(commits))
	for component := range commits {
		components = append(components, component)
	}
	sort.Strings(components)
	ids := make([]int64, len(components))
	var wg sync.WaitGroup
	for i, component := range components {
		wg.Go(func() {
			name, source := component, "image"
			if component == "" {
				name, source = r.App, "checkout"
			}
			d := Deployment{
				Ref:         commits[component],
				Environment: EnvironmentName(r.Environment, component, r.App),
				Production:  r.Environment == "production",
				Description: meta.Description,
				Payload: map[string]string{
					"app": r.App, "environment": r.Environment, "component": name,
					"commit_source": source, "release_id": meta.ReleaseID,
					"operator": meta.Operator, "runner": meta.Runner,
				},
			}
			id, err := r.Client.CreateDeployment(ctx, d)
			if err != nil {
				r.warnCreate(component, d.Ref, err)
				return
			}
			if err := r.Client.CreateStatus(ctx, id, state, meta.Description); err != nil {
				r.warn(component, "could not mark the deployment "+state, err)
			}
			ids[i] = id
		})
	}
	wg.Wait()
	out := map[string]int64{}
	for i, component := range components {
		if ids[i] != 0 {
			out[component] = ids[i]
		}
	}
	return out
}

func (r *Reporter) warn(component, what string, err error) {
	if r.Warn == nil {
		return
	}
	where := EnvironmentName(r.Environment, component, r.App)
	if err == nil {
		r.Warn(fmt.Sprintf("%s: %s", where, what))
		return
	}
	r.Warn(fmt.Sprintf("%s: %s: %v", where, what, err))
}

// warnCreate explains a refused creation. GitHub answers 422 for a commit it
// has never seen: one built or deployed from a checkout that was not pushed.
func (r *Reporter) warnCreate(component, ref string, err error) {
	what := "could not create a deployment for " + short(ref)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == 422 {
		what += " (is the commit pushed?)"
	}
	r.warn(component, what, err)
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}
