package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/buildinfo"
	"github.com/labstack/onebox/internal/journal"
	"github.com/labstack/onebox/internal/proxy"
	"github.com/labstack/onebox/internal/release"
)

// StatusSnapshot is the machine-readable, best-effort view of one application.
// Complete says whether every configured status source was observed. Diverged
// only reports divergence that was positively observed; an unavailable source
// makes the snapshot incomplete rather than inventing a healthy or unhealthy
// state.
type StatusSnapshot struct {
	App             string            `json:"app"`
	Host            string            `json:"host"`
	CapturedAt      time.Time         `json:"captured_at"`
	RecordedRelease string            `json:"recorded_release,omitempty"`
	Roles           []StatusRole      `json:"roles"`
	Services        []StatusService   `json:"services"`
	Orphans         []StatusOrphan    `json:"orphans"`
	Schedules       []StatusSchedule  `json:"schedules"`
	Incomplete      *StatusIncomplete `json:"incomplete,omitempty"`
	Proxy           *StatusProxy      `json:"proxy,omitempty"`
	Diverged        bool              `json:"diverged"`
	Complete        bool              `json:"complete"`
	Warnings        []StatusWarning   `json:"warnings,omitempty"`
	Runner          buildinfo.Runner  `json:"runner"`
}

// StatusRole is one configured application role and its observed containers.
type StatusRole struct {
	Name            string            `json:"name"`
	Service         string            `json:"service"`
	Mode            string            `json:"mode"`
	DesiredReplicas int               `json:"desired_replicas"`
	Containers      []StatusContainer `json:"containers"`
	Diverged        bool              `json:"diverged"`
	Issues          []string          `json:"issues,omitempty"`
}

// StatusService is one configured service and its observed containers.
// Services converge independently, so their release labels are facts but
// are not compared with the application's recorded release.
type StatusService struct {
	Name       string            `json:"name"`
	Containers []StatusContainer `json:"containers"`
	Diverged   bool              `json:"diverged"`
	Issues     []string          `json:"issues,omitempty"`
}

// StatusOrphan is an app-owned running Compose service that is absent from the
// active declaration. It can still be routable, so its presence is always
// divergence even when the container itself is healthy.
type StatusOrphan struct {
	Service    string            `json:"service"`
	Containers []StatusContainer `json:"containers"`
}

// StatusContainer contains only non-secret Docker status facts.
type StatusContainer struct {
	ID          string `json:"id"`
	Release     string `json:"release,omitempty"`
	Revision    string `json:"revision,omitempty"`
	Health      string `json:"health"`
	HandoffRole string `json:"handoff_role,omitempty"`
}

// StatusIncomplete is the resumable portion of an unfinished deployment.
type StatusIncomplete struct {
	DeployID        string   `json:"deploy_id"`
	Epoch           int      `json:"epoch"`
	PreviousRelease string   `json:"previous_release,omitempty"`
	GateOpen        bool     `json:"gate_open"`
	Completed       []string `json:"completed"`
	Operator        string   `json:"operator,omitempty"`
	GitSHA          string   `json:"git_sha,omitempty"`
	StartedAt       string   `json:"started_at,omitempty"`
}

// StatusProxy is the structured state of the host-managed proxy. It is absent
// when this application does not manage the host proxy.
type StatusProxy struct {
	Managed           bool                `json:"managed"`
	Container         *StatusContainer    `json:"container,omitempty"`
	LocalConfigHash   string              `json:"local_config_hash,omitempty"`
	AppliedConfigHash string              `json:"applied_config_hash,omitempty"`
	ConfigDiverged    bool                `json:"config_diverged"`
	Owner             string              `json:"owner,omitempty"`
	Certificates      []StatusCertificate `json:"certificates"`
	Diverged          bool                `json:"diverged"`
	Complete          bool                `json:"complete"`
	Issues            []string            `json:"issues,omitempty"`
}

// StatusCertificate is the public, private-key-free portion of an ACME entry.
// Resolver is the store key that holds the certificate and Store is the host
// path of the store file. Orphaned marks a certificate that no resolver in the
// host's applied static configuration writes to that store: nothing renews it, so it is never
// overdue and never makes the proxy diverge.
type StatusCertificate struct {
	Domain         string    `json:"domain"`
	Resolver       string    `json:"resolver"`
	Store          string    `json:"store"`
	NotAfter       time.Time `json:"not_after"`
	DaysRemaining  int       `json:"days_remaining"`
	RenewalOverdue bool      `json:"renewal_overdue"`
	Orphaned       bool      `json:"orphaned"`
}

// StatusWarning describes an observation that could not be completed.
type StatusWarning struct {
	Component string `json:"component"`
	Message   string `json:"message"`
}

type statusSnapshotRead struct {
	component string
	run       func() error
	err       error
}

const (
	statusProxyContainerRead = iota
	statusProxyAppliedHashRead
	statusProxyOwnerRead
	statusProxyCertificatesRead
	statusProxyLocalHashRead
	statusProxyReadCount
)

var statusProxyReadComponents = [statusProxyReadCount]string{
	"proxy.container",
	"proxy.applied_config",
	"proxy.owner",
	"proxy.certificates",
	"proxy.local_config",
}

// StatusSnapshot observes the same host facts as Status without rendering or
// turning ordinary read failures into a total failure. All independent reads
// run in one concurrent wave. Cancellation is different: callers asked the
// operation to stop, so it is returned as an error instead of partial data.
func (e *Engine) StatusSnapshot(ctx context.Context) (StatusSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return StatusSnapshot{}, err
	}

	snapshot := StatusSnapshot{
		App:        e.Spec.Name,
		Host:       e.T.Host(),
		CapturedAt: e.Opts.Now().UTC(),
		Runner:     e.Opts.Runner,
		Roles:      make([]StatusRole, 0, len(e.Spec.ReleaseOrder())),
		Services:   make([]StatusService, 0, len(e.Spec.ServiceNames())),
		Orphans:    []StatusOrphan{},
		Schedules:  []StatusSchedule{},
		Complete:   true,
	}

	var (
		recorded  string
		byService map[string][]svcContainer
		inc       journal.Summary
		incFound  bool
		px        proxyRaw
		schedules []StatusSchedule
	)

	reads := []statusSnapshotRead{
		{
			component: "current_release",
			run: func() (err error) {
				recorded, err = release.Current(ctx, e.T, e.names())
				return err
			},
		},
		{
			component: "containers",
			run: func() (err error) {
				byService, err = e.projectContainers(ctx)
				return err
			},
		},
		{
			component: "incomplete_deployment",
			run: func() error {
				s, err := e.FindIncomplete(ctx)
				if errors.Is(err, ErrNoIncomplete) {
					return nil
				}
				if err != nil {
					return err
				}
				inc, incFound = s, true
				return nil
			},
		},
		{
			component: "schedules",
			run: func() (err error) {
				schedules, err = e.scheduleStatuses(ctx)
				return err
			},
		},
	}

	proxyReadStart := len(reads)
	if e.Spec.Proxy.Managed {
		proxyReads := e.proxyReads(ctx, &px)
		for i, run := range proxyReads {
			component := fmt.Sprintf("proxy.read_%d", i)
			if i < len(statusProxyReadComponents) {
				component = statusProxyReadComponents[i]
			}
			reads = append(reads, statusSnapshotRead{component: component, run: run})
		}
	}

	// gather already provides the transport-safe concurrent wave used by Status.
	// Wrappers retain each component's error so partial observations can be named.
	fns := make([]func() error, 0, len(reads))
	for i := range reads {
		fns = append(fns, func() error {
			reads[i].err = reads[i].run()
			return nil
		})
	}
	_ = gather(fns...)

	if err := statusSnapshotContextError(ctx, reads); err != nil {
		return StatusSnapshot{}, err
	}

	for _, read := range reads {
		if read.err == nil {
			continue
		}
		snapshot.Complete = false
		snapshot.Warnings = append(snapshot.Warnings, StatusWarning{
			Component: read.component,
			Message:   read.err.Error(),
		})
	}

	releaseComplete := reads[0].err == nil
	containersComplete := reads[1].err == nil
	revisionComparisonComplete := true
	snapshot.RecordedRelease = recorded
	var expectedRevisions map[string]string
	if releaseComplete && containersComplete {
		var err error
		expectedRevisions, err = e.statusWorkloadRevisions(ctx, recorded, byService)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return StatusSnapshot{}, err
			}
			snapshot.Complete = false
			revisionComparisonComplete = false
			snapshot.Warnings = append(snapshot.Warnings, StatusWarning{
				Component: "current_release_runtime",
				Message:   err.Error(),
			})
		}
	}
	for _, roleName := range e.Spec.ReleaseOrder() {
		role := e.Spec.Workloads[roleName]
		status := makeStatusRole(roleName, role, byService[roleName], recorded, expectedRevisions[roleName], releaseComplete, revisionComparisonComplete, containersComplete)
		snapshot.Diverged = snapshot.Diverged || status.Diverged
		snapshot.Roles = append(snapshot.Roles, status)
	}
	for _, serviceName := range e.Spec.ServiceNames() {
		status := makeStatusService(serviceName, byService[serviceName], containersComplete)
		snapshot.Diverged = snapshot.Diverged || status.Diverged
		snapshot.Services = append(snapshot.Services, status)
	}
	if containersComplete {
		snapshot.Orphans = e.statusOrphans(byService)
		snapshot.Diverged = snapshot.Diverged || len(snapshot.Orphans) > 0
	}
	if reads[3].err == nil {
		snapshot.Schedules = schedules
		for _, status := range schedules {
			snapshot.Diverged = snapshot.Diverged || status.Diverged
		}
	}

	if reads[2].err == nil && incFound {
		snapshot.Incomplete = makeStatusIncomplete(inc)
		snapshot.Diverged = true
	}

	if e.Spec.Proxy.Managed {
		proxyComplete := make([]bool, len(reads)-proxyReadStart)
		for i := proxyReadStart; i < len(reads); i++ {
			proxyComplete[i-proxyReadStart] = reads[i].err == nil
		}
		proxyStatus, parseWarning := makeStatusProxy(px, proxyComplete, snapshot.CapturedAt, e.Spec.Name, e.Opts.Environment)
		snapshot.Proxy = &proxyStatus
		snapshot.Diverged = snapshot.Diverged || proxyStatus.Diverged
		snapshot.Complete = snapshot.Complete && proxyStatus.Complete
		if parseWarning != nil {
			snapshot.Warnings = append(snapshot.Warnings, *parseWarning)
		}
	}

	return snapshot, nil
}

func statusSnapshotContextError(ctx context.Context, reads []statusSnapshotRead) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, read := range reads {
		if errors.Is(read.err, context.Canceled) || errors.Is(read.err, context.DeadlineExceeded) {
			return read.err
		}
	}
	return nil
}

func makeStatusRole(name string, role app.Workload, raw []svcContainer, recorded, expectedRevision string, releaseComplete, revisionComparisonComplete, containersComplete bool) StatusRole {
	status := StatusRole{
		Name:            name,
		Service:         name,
		Mode:            role.Mode(),
		DesiredReplicas: role.Count(),
		Containers:      makeStatusContainers(raw),
	}
	if !containersComplete {
		return status
	}
	if len(status.Containers) != status.DesiredReplicas {
		status.Issues = append(status.Issues, fmt.Sprintf("replica count is %d; want %d", len(status.Containers), status.DesiredReplicas))
	}
	if role.Mode() == "handoff" && !observedActiveHandoff(raw) {
		status.Issues = append(status.Issues, "no single healthy active handoff container confirmed")
	}
	for _, container := range status.Containers {
		if releaseComplete {
			switch {
			case recorded == "":
				status.Issues = append(status.Issues, fmt.Sprintf("container %s is running but no release is recorded", container.ID))
			case container.Release == "":
				status.Issues = append(status.Issues, fmt.Sprintf("container %s is not onebox-deployed", container.ID))
			case revisionComparisonComplete && !workloadReleaseMatches(container.Release, container.Revision, recorded, expectedRevision):
				status.Issues = append(status.Issues, fmt.Sprintf("container %s runs release %s; recorded release is %s", container.ID, container.Release, strings.TrimSpace(recorded)))
			}
		}
		if container.Health != "healthy" && container.Health != "none" {
			status.Issues = append(status.Issues, fmt.Sprintf("container %s health is %s", container.ID, container.Health))
		}
	}
	status.Diverged = len(status.Issues) > 0
	return status
}

func makeStatusService(name string, raw []svcContainer, containersComplete bool) StatusService {
	status := StatusService{Name: name, Containers: makeStatusContainers(raw)}
	if !containersComplete {
		return status
	}
	if len(status.Containers) == 0 {
		status.Issues = append(status.Issues, "not running")
	}
	for _, container := range status.Containers {
		if container.Health != "healthy" && container.Health != "none" {
			status.Issues = append(status.Issues, fmt.Sprintf("container %s is %s", container.ID, container.Health))
		}
	}
	status.Diverged = len(status.Issues) > 0
	return status
}

func makeStatusContainers(raw []svcContainer) []StatusContainer {
	containers := make([]StatusContainer, 0, len(raw))
	for _, container := range raw {
		containers = append(containers, StatusContainer{
			ID:          container.id,
			Release:     container.release,
			Revision:    container.revision,
			Health:      container.health,
			HandoffRole: container.handoffRole,
		})
	}
	sort.Slice(containers, func(i, j int) bool { return containers[i].ID < containers[j].ID })
	return containers
}

func (e *Engine) statusOrphans(byService map[string][]svcContainer) []StatusOrphan {
	declared := make(map[string]struct{}, len(e.Spec.Workloads)+len(e.Spec.Services))
	for name := range e.Spec.Workloads {
		declared[name] = struct{}{}
	}
	for name := range e.Spec.Services {
		declared[name] = struct{}{}
	}

	orphans := []StatusOrphan{}
	for _, name := range sortedNames(byService) {
		if _, ok := declared[name]; ok {
			continue
		}
		orphans = append(orphans, StatusOrphan{
			Service:    name,
			Containers: makeStatusContainers(byService[name]),
		})
	}
	return orphans
}

func makeStatusIncomplete(summary journal.Summary) *StatusIncomplete {
	completed := make([]string, 0, len(summary.Done))
	for step, done := range summary.Done {
		if done {
			completed = append(completed, step)
		}
	}
	sort.Strings(completed)
	return &StatusIncomplete{
		DeployID:        summary.DeployID,
		Epoch:           summary.Epoch,
		PreviousRelease: summary.PrevRelease,
		GateOpen:        summary.GateOpen,
		Completed:       completed,
		Operator:        summary.Operator,
		GitSHA:          summary.GitSHA,
		StartedAt:       summary.StartedAt,
	}
}

func makeStatusProxy(raw proxyRaw, readComplete []bool, now time.Time, application, environment string) (StatusProxy, *StatusWarning) {
	complete := func(index int) bool { return index < len(readComplete) && readComplete[index] }
	status := StatusProxy{
		Managed:      true,
		Certificates: []StatusCertificate{},
		Complete:     len(readComplete) == statusProxyReadCount,
	}
	for i := range statusProxyReadCount {
		status.Complete = status.Complete && complete(i)
	}

	if complete(statusProxyContainerRead) {
		if len(raw.ids) == 0 {
			status.Issues = append(status.Issues, "not running")
		} else {
			status.Container = &StatusContainer{ID: raw.ids[0], Health: raw.health}
			if raw.health != "healthy" {
				status.Issues = append(status.Issues, fmt.Sprintf("container health is %s", raw.health))
			}
		}
		if !raw.discovery {
			status.Issues = append(status.Issues, "discovery controller is not running")
		}
	}

	if complete(statusProxyLocalHashRead) {
		status.LocalConfigHash = raw.localHash
	}
	// A refused read leaves raw.applied empty, which is not the same as "the
	// host applied nothing". Publishing the hash or comparing it would have
	// the JSON assert divergence — the field an agent branches on — about a
	// file that was never read. renderProxy refuses the same comparison.
	if complete(statusProxyAppliedHashRead) && raw.appliedIssue == "" {
		status.AppliedConfigHash = raw.applied
		local, _ := proxy.ParseIdentity(raw.localHash)
		if complete(statusProxyLocalHashRead) && len(proxyDriftParts(raw.applied, local)) > 0 {
			status.ConfigDiverged = true
			status.Issues = append(status.Issues, "local and applied configuration hashes differ")
		}
	}

	if complete(statusProxyAppliedHashRead) && raw.appliedIssue != "" {
		status.Complete = false
		status.Issues = append(status.Issues, raw.appliedIssue)
	}
	if complete(statusProxyCertificatesRead) && raw.acmeIssue != "" {
		status.Complete = false
		status.Issues = append(status.Issues, raw.acmeIssue)
	}
	if complete(statusProxyCertificatesRead) && raw.certConfigIssue != "" {
		status.Complete = false
		status.Issues = append(status.Issues, raw.certConfigIssue)
	}
	if complete(statusProxyOwnerRead) {
		status.Owner = raw.owner
		// The read returned, but it returned a record we would not act on.
		// Reporting it complete would have the JSON assert an owner (or an
		// unclaimed host) that the engine refuses.
		if raw.ownerIssue != "" {
			status.Complete = false
			status.Issues = append(status.Issues, raw.ownerIssue)
		} else if issue := raw.ownershipIssue(application, environment); issue != "" {
			status.Issues = append(status.Issues, issue)
		}
	}

	var parseWarning *StatusWarning
	// A refused store leaves raw.acme empty, and CertExpiries reads empty
	// input as "no certificates" without error — so today this gate changes
	// no output: the certificate list is empty either way and Complete is
	// already false. It is here so the empty-input coincidence is not what
	// keeps the snapshot honest. Should CertExpiries ever report on partial
	// input, the ungated form would answer "nothing is near expiry" about a
	// store it never opened.
	if complete(statusProxyCertificatesRead) && raw.acmeIssue == "" {
		certs, err := judgeCertificates(raw.acme, raw.certStores, now)
		if err != nil {
			status.Complete = false
			status.Issues = append(status.Issues, "certificate store is unreadable")
			parseWarning = &StatusWarning{Component: "proxy.certificates", Message: err.Error()}
		} else {
			for _, cert := range certs {
				status.Certificates = append(status.Certificates, StatusCertificate{
					Domain:         cert.Domain,
					Resolver:       cert.Resolver,
					Store:          cert.Store,
					NotAfter:       cert.NotAfter.UTC(),
					DaysRemaining:  cert.Days,
					RenewalOverdue: cert.Overdue,
					Orphaned:       cert.Orphaned,
				})
				if cert.Overdue {
					status.Issues = append(status.Issues, fmt.Sprintf("certificate renewal is overdue for %s (resolver %s, %s)", cert.Domain, cert.Resolver, cert.Store))
				}
			}
		}
	}

	status.Diverged = len(status.Issues) > 0
	return status, parseWarning
}
