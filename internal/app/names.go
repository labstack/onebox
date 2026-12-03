package app

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// Derived names are contract. Once a volume exists its name can never change
// without moving data, so every pattern here is fixed and pinned by a golden
// test. Workload containers use the human-facing <app>-<component>-<replica>
// grammar. Containers Onebox runs from its own images — managed services, their
// restore drills, and the host proxy — use onebox-<component> with no ordinal,
// because none of them has replicas. Persistent and provider-internal names use
// the injective join below under onebox_.
//
// Persistent and provider-internal identifiers are joined with underscores.
// Hyphens would be ambiguous there: `onebox-<service>-<volume>` maps both
// (a-b, c) and (a, b-c) to `onebox-a-b-c`. Underscore is excluded from the
// identifier grammar and accepted in project and volume names, which makes that
// derivation injective.
// Container names are joined with plain hyphens and are never parsed back: the
// engine finds containers by label and compares names it derived itself. They
// are distinct on a host because it has one application, the last segment is a
// replica ordinal, `new` or `restore`, and no service name may end `-restore`.
// Backup units and credential files, which join two authored identifiers,
// still escape an authored hyphen as `--`.
const (
	// ProxyProject and IngressNetwork are host-scoped.
	ProxyProject   = "onebox-proxy"
	IngressNetwork = "onebox-ingress"

	// Namespace begins every name Onebox derives outside the author's own
	// containers: onebox-<component> for what it runs from its own images, and
	// onebox_<component>_... for data and plumbing. Neither carries the
	// application: a host has one, the onebox.app label records which, and the host
	// is released only after these resources are removed.
	Namespace = "onebox"

	// ServiceNetworkName is the last segment of the network that joins workloads
	// to managed services.
	ServiceNetworkName = "services"

	// HostNamespace is the last segment of HostStateDir, the state shared by
	// everything on the box.
	HostNamespace = "_host"

	// AppNamespace holds the application's state. It is fixed rather than the
	// application's name: a host has one application, and the host owner record
	// says which.
	AppNamespace = "app"

	// AppMarkerFile is the ownership marker inside AppDir.
	AppMarkerFile = ".onebox-app"

	// DefaultBasePath follows the platform convention for variable state owned
	// by a program that installs nothing of its own.
	DefaultBasePath = "/var/lib/onebox"

	// HostStateDir holds the host owner record, the host lock, the host journal
	// and the proxy. It is fixed, not under basePath. basePath says where one
	// application's state lives; a host path that moved with it gave every
	// basePath its own owner record, so a second application with another
	// basePath could claim the same host — and every name Onebox derives
	// without the application relies on one application per host.
	HostStateDir = DefaultBasePath + "/" + HostNamespace

	// TestHostStateDirEnv is the environment variable the ob command reads to
	// call SetTestHostStateDir, for test suites that drive the binary and
	// cannot write to /var/lib, or that keep a fixture's host state inside the
	// fixture's own directory so its cleanup removes it. Fixture applications
	// must still not run on one machine at the same time: units and managed
	// containers carry no application. It is not a supported setting — with it,
	// one host can hold several owner records — and ob warns when it is set.
	TestHostStateDirEnv = "ONEBOX_TEST_HOST_STATE_DIR"
)

// Names derives every generated name for one project and environment.
type Names struct {
	App      string
	BasePath string
}

// NamesFor resolves the base path for an environment, falling back to the
// project value and then to the documented default.
func (p *Spec) NamesFor(env string) Names {
	base := p.BasePath
	if e, ok := p.Environments[env]; ok && e.BasePath != "" {
		base = e.BasePath
	}
	if base == "" {
		base = DefaultBasePath
	}
	return Names{App: p.Name, BasePath: base}
}

// ComposeProject is the application's Compose project. It is the application
// identifier alone, which cannot collide with any derived name because
// identifiers contain no underscore and may not be or begin `onebox`.
func (n Names) ComposeProject() string { return n.App }

// ComposeCreatedApplicationNetwork reports whether a network with no
// onebox.app label is still this application's: Compose created it for the
// application's own project, as it does when the project's Compose file runs a
// proxy beside the workloads before Onebox creates the network. Docker cannot
// label it afterwards. The engine and preflight both decide with this, so
// preflight predicts the engine exactly; a project label on any other name
// proves nothing.
func (n Names) ComposeCreatedApplicationNetwork(network, composeProject string) bool {
	return network == n.ApplicationNetwork() && composeProject == n.ComposeProject()
}

// ApplicationNetwork is the stable default network shared by every workload
// in the application Compose project. It is created outside Compose so a
// release teardown cannot remove a network that still has an unmanaged proxy
// or another long-lived endpoint attached.
func (n Names) ApplicationNetwork() string { return join(n.App, "default") }

// ServiceProject is a supporting service's own Compose project, kept separate
// from the application's so a release or rollback cannot remove it.
func (n Names) ServiceProject(service string) string {
	return join(Namespace, service)
}

// ServiceContainer is a managed service's container. The name says who runs it,
// not who owns it: the onebox.app label carries ownership, and a host has one
// application, so the application in the name would tell an operator nothing.
// There is no ordinal because a managed service is always a singleton.
func (n Names) ServiceContainer(service string) string {
	return Namespace + "-" + service
}

// ServiceNetwork joins the application to its services. It is one network per
// application rather than per service: workloads reach a service by its
// declared name, and a network per service would mean every workload joining
// several to say the same thing.
//
// It would collide with the project of a service called "services", so that
// name is reserved. It is created once, outside any release, because the
// services attached to it outlive every release.
func (n Names) ServiceNetwork() string { return join(Namespace, ServiceNetworkName) }

// ServiceDir holds what services need and releases must not touch: their
// generated Compose documents and their credentials.
func (n Names) ServiceDir() string { return path.Join(n.AppDir(), "services") }

// ServiceFile is a service's generated Compose document on the target.
func (n Names) ServiceFile(service string) string {
	return path.Join(n.ServiceDir(), service+".yaml")
}

// BackupAdapterDir holds generated backup configuration: a credential wrapper
// and optional additional certificate authorities. The whole directory is
// mounted read-only; WAL-G itself belongs to the PostgreSQL image.
//
// A directory rather than two file mounts, and that is not tidiness. Onebox
// replaces generated files atomically, by writing a temporary file and renaming
// it over the target — which gives the path a new inode. A Docker bind-mount of
// a *file* is bound to the inode, so an atomically replaced file silently
// disappears from inside the running container: the mount still points at the
// inode that was unlinked. Mounting the directory keeps the mount stable.
//
// It is keyed by the adapter format, not WAL-G's version. Image and tool
// versions are selected together by the image digest.
func (n Names) BackupAdapterDir(service string) string {
	return path.Join(n.AppDir(), "backup", "runtime", service, BackupAdapterFormat)
}

// BackupWrapperFile is the generated credential wrapper. It sits beside the
// optional trust store and holds no secret: it names credential entries and
// reads their values from the environment.
func (n Names) BackupWrapperFile(service string) string {
	return path.Join(n.BackupAdapterDir(service), "onebox-wal-g")
}

// BackupTrustStoreFile is an optional host certificate authority bundle. It is
// mounted only when present, supplementing the public certificate roots in the
// image for private backup endpoints.
func (n Names) BackupTrustStoreFile(service string) string {
	return path.Join(n.BackupAdapterDir(service), "ca-certificates.crt")
}

// ServiceSecretFile holds the credential Onebox generates on the target. It is
// written once and never travels: not in the project, not in the rendered
// runtime, not in the digest.
func (n Names) ServiceSecretFile(service string) string {
	return path.Join(n.ServiceDir(), service+".secret.env")
}

// BackupSecretDir contains lifecycle-only mode-0600 credential files on
// the target. Plans and units refer to these paths and named entries only.
func (n Names) BackupSecretDir() string {
	return path.Join(n.AppDir(), "backup", "secrets")
}

func (n Names) BackupCredentialFile(service, target string) string {
	return path.Join(n.BackupSecretDir(), runtimeName(service, target)+".env")
}

// BackupLifecycleStateFile is the durable target-side source used before
// rendering a managed service. It is separate from active-volume selection:
// one binds lifecycle/image policy, the other binds the physical data volume.
func (n Names) BackupLifecycleStateFile(service string) string {
	return path.Join(n.AppDir(), "backup", "state", service+".lifecycle.json")
}

// ServiceVersionFile records the version that last ran successfully. The
// running container's image is not the same fact: after a refused or failed
// upgrade the image may be a version that never opened the data directory, and
// treating it as authoritative traps the operator on the way back.
func (n Names) ServiceVersionFile(service string) string {
	return path.Join(n.ServiceDir(), service+".version")
}

// ServiceClientFile holds the connection details workloads read, under the
// names Onebox chose. It is derived from the credential file on the target,
// for the same reason.
func (n Names) ServiceClientFile(service string) string {
	return path.Join(n.ServiceDir(), service+".client.env")
}

// ServiceAliasFile holds the same connection under the names one workload
// asked for. It is per workload because two workloads may want different
// names for the same database, and per service because a workload may need
// several.
func (n Names) ServiceAliasFile(service, workload string) string {
	return path.Join(n.ServiceDir(), service+"."+workload+".env")
}

// WorkloadVolume and ServiceVolume share a pattern. That is safe only because
// workload and service identifiers are unique across both blocks, which the
// loader enforces; without that rule these would collide.
func (n Names) WorkloadVolume(workload, volume string) string {
	return join(Namespace, workload, volume)
}

func (n Names) ServiceVolume(service, volume string) string {
	return join(Namespace, service, volume)
}

func (n Names) BackupRestoreProject(service string) string {
	return join(Namespace, service, "restore")
}

// BackupRestoreContainer is the transient restore-drill container beside a
// managed service, named like the service it restores. checkServiceName keeps
// it apart from a service's own container.
func (n Names) BackupRestoreContainer(service string) string {
	return Namespace + "-" + service + restoreSuffix
}

func (n Names) BackupRestoreNetwork(service string) string {
	return join(Namespace, service, "restore-net")
}

func (n Names) BackupRestoreVolume(service string) string {
	return join(Namespace, service, "restore-stage")
}

// ScheduledJobUnit is the systemd unit name without its suffix.
func (n Names) ScheduledJobUnit(job string) string {
	return JobUnitPrefix + job
}

// ScheduleRunLock serializes host-fired jobs with every operation holding the
// application deploy lock. The file is only the kernel flock rendezvous; the
// existing application lock remains the durable owner/fencing record.
func (n Names) ScheduleRunLock() string { return path.Join(n.AppDir(), "schedule.lock") }

// ScheduledJobRunLock prevents a timer catch-up or manual systemd start from
// overlapping another run of the same job without serializing unrelated jobs.
func (n Names) ScheduledJobRunLock(job string) string {
	return path.Join(n.AppDir(), "schedule", job+".lock")
}

// ScheduledJobRunState is ephemeral, non-secret status written by the runner.
func (n Names) ScheduledJobRunState(job string) string {
	return path.Join(n.AppDir(), "schedule", job+".state")
}

// ScheduledJobRunInputs is the one-shot file `ob job run` leaves for the
// next operator activation. The runner consumes and deletes it.
func (n Names) ScheduledJobRunInputs(job string) string {
	return path.Join(n.AppDir(), "schedule", job+".inputs")
}

// ScheduledJobPause records that an operator stopped this job's timer. It
// lives on the host rather than in the project because a pause is an
// operational decision about one machine, and it has to outlast the deploy
// that would otherwise re-enable the timer underneath it.
func (n Names) ScheduledJobPause(job string) string {
	return path.Join(n.AppDir(), "schedule", job+".paused")
}

// BackupUnit is the systemd unit name without its suffix, so the .service and
// .timer that pair together cannot be spelled differently. It carries neither
// the application nor the environment: the host owner record names both.
func (n Names) BackupUnit(service, operation string) string {
	return BackupUnitPrefix + runtimeName(service, operation)
}

// JobUnitPrefix and BackupUnitPrefix are the systemd namespaces Onebox owns
// outright. They are disjoint, and that is not cosmetic: the job scheduler
// removes every unit in its namespace that the project no longer declares, and
// backup timers once named inside it were deleted by the next deploy — every
// scheduled backup silently stopped.
const (
	JobUnitPrefix    = Namespace + "-job-"
	BackupUnitPrefix = Namespace + "-backup-"
)

// Container is a workload's stable runtime slot. It carries the application,
// component, and a one-based replica ordinal — including singleton workloads,
// because replicas can change and a rollout moves containers between slots. The
// application keeps the author's containers distinct from the onebox-* ones
// Onebox runs, and from anything else the operator runs on the host.
func (n Names) Container(workload string, replica int) string {
	return containerName(n.App, workload, replica)
}

// TransientContainer is the name a rollout gives a new container before it takes
// a stable slot. It is application-scoped like every other name, and belongs in
// the preflight collision check.
func (n Names) TransientContainer(workload string) string {
	return n.App + "-" + workload + "-new"
}

// Router and ProxyService name the proxy's routing objects. They are part of the
// contract rather than an implementation detail, because they become permanent
// the first time a release ships.
//
// A router carries an `r` prefix on its index. Without it, router 2 of a
// workload derives the same string as that workload's second replica container —
// harmless while the two live in different namespaces, and a trap the moment
// anyone reads one list and assumes the other.
func (n Names) Router(workload string, route int) string {
	return join(Namespace, workload, fmt.Sprintf("r%d", route))
}

func (n Names) ProxyService(workload string) string {
	return join(Namespace, workload)
}

// ProxyServiceFor is the Traefik backend for one route.
//
// A workload may declare several routes on different ports, and a backend
// carries the port — so one backend per workload cannot describe them. Every
// route after the first would overwrite the port of the ones before it, and
// the whole workload would answer on whichever port happened to be declared
// last. Route zero keeps the workload's own name so a single-routed workload's
// labels do not move.
func (n Names) ProxyServiceFor(workload string, route int) string {
	if route == 0 {
		return n.ProxyService(workload)
	}
	return join(Namespace, workload, fmt.Sprintf("r%d", route))
}

// AppDir, ReleasesDir, ReleaseDir, CurrentLink and HostDir are the remote layout.
func (n Names) AppDir() string      { return path.Join(n.BasePath, AppNamespace) }
func (n Names) ReleasesDir() string { return path.Join(n.AppDir(), "releases") }

// AppMarker records which application's state AppDir holds. AppDir is a fixed,
// generic name under an operator-chosen basePath, so a directory of that name
// may predate Onebox: bootstrap refuses to adopt one without the marker, and
// destroy removes nothing without it.
func (n Names) AppMarker() string { return path.Join(n.AppDir(), AppMarkerFile) }
func (n Names) ReleaseDir(id string) string {
	return path.Join(n.ReleasesDir(), id)
}
func (n Names) CurrentLink() string { return path.Join(n.AppDir(), "current") }
func (n Names) HostDir() string {
	if testHostStateDir != "" {
		return testHostStateDir
	}
	return HostStateDir
}

// testHostStateDir is set only by SetTestHostStateDir. Nothing in the product
// reads the environment for it: the ob command does, loudly, and test suites
// set it directly.
var testHostStateDir string

// SetTestHostStateDir relocates host state for a test suite, and returns the
// function that restores it. A relative dir is refused, not ignored.
func SetTestHostStateDir(dir string) (restore func(), err error) {
	if !path.IsAbs(dir) {
		return nil, fmt.Errorf("test host state directory %q is not an absolute path", dir)
	}
	previous := testHostStateDir
	testHostStateDir = path.Clean(dir)
	return func() { testHostStateDir = previous }, nil
}

// HostJournalDir holds the journal of operations on the host itself, such as
// applying the proxy.
func (n Names) HostJournalDir() string { return path.Join(n.HostDir(), "journal") }

// HostOwnerPath is where the host owner record lives. Preflight and the engine
// both probe it, and a preflight that reads a different path than the mutation
// it precedes would report an owned host as unclaimed.
func (n Names) HostOwnerPath() string { return n.HostDir() + "/owner" }

// All returns every container-runtime name a project derives, sorted. Preflight
// checks each against foreign resources on the target, and the golden test pins
// the set so a change that would rename an existing volume fails loudly.
//
// Routers and proxy services are deliberately absent: they are labels, not
// runtime objects, so they cannot collide with a container and including them
// would make preflight report conflicts that do not exist.
func (p *Spec) All(env string) []string {
	n := p.NamesFor(env)
	out := []string{n.ComposeProject(), n.ApplicationNetwork()}
	for _, w := range sortedKeys(p.Workloads) {
		wl := p.Workloads[w]
		out = append(out, n.Container(w, 1), n.TransientContainer(w))
		for i := 2; i <= wl.Replicas; i++ {
			out = append(out, n.Container(w, i))
		}
		for _, v := range wl.Volumes {
			if !v.IsBind() {
				out = append(out, n.WorkloadVolume(w, v.Name))
			}
		}
	}
	for _, s := range sortedKeys(p.Services) {
		out = append(out, n.ServiceProject(s), n.ServiceContainer(s))
		for _, v := range p.Services[s].Volumes {
			out = append(out, n.ServiceVolume(s, v))
		}
		if p.Services[s].Backup != nil {
			out = append(out,
				n.BackupRestoreProject(s),
				n.BackupRestoreContainer(s),
				n.BackupRestoreNetwork(s),
				n.BackupRestoreVolume(s),
			)
		}
	}
	if len(p.Services) > 0 {
		out = append(out, n.ServiceNetwork())
	}
	sort.Strings(out)
	return out
}

// NormalisedRoutes returns the workload's routes. It remains the single
// accessor used by rendering and validation so route normalization can evolve
// without spreading representation knowledge through the codebase.
func (w Workload) NormalisedRoutes() []Route { return w.Routes }

// HostPattern returns the validated hostname matcher represented by the route.
// Authored regular expressions never reach Traefik.
func (r Route) HostPattern() string { return r.Hostname }

// IsWildcard reports whether the hostname begins with the complete wildcard
// label accepted by the project contract.
func (r Route) IsWildcard() bool { return strings.HasPrefix(r.Hostname, "*.") }

// HostSuffix returns the exact suffix below a wildcard label.
func (r Route) HostSuffix() string { return strings.TrimPrefix(r.Hostname, "*.") }

// HasTerminatingTLS reports whether the resolved project needs the managed
// proxy's certificate resolver. Passthrough routes carry TLS without asking
// the proxy to obtain or present a certificate.
func (p *Spec) HasTerminatingTLS() bool {
	if p == nil {
		return false
	}
	for _, workload := range p.Workloads {
		for _, route := range workload.NormalisedRoutes() {
			if route.TLS == "terminate" {
				return true
			}
		}
	}
	return false
}

// HasExactTerminatingTLS reports whether an exact-host router needs the
// managed HTTP-01 resolver. Wildcard routers use a separate DNS-01 resolver so
// adding one cannot change renewal policy for existing exact routes.
func (p *Spec) HasExactTerminatingTLS() bool {
	if p == nil {
		return false
	}
	for _, w := range p.Workloads {
		for _, route := range w.NormalisedRoutes() {
			if !route.IsWildcard() && route.TLS == "terminate" {
				return true
			}
		}
	}
	return false
}

// HasWildcardTerminatingTLS reports whether the managed certificate resolver
// must be able to issue a wildcard certificate.
func (p *Spec) HasWildcardTerminatingTLS() bool {
	if p == nil {
		return false
	}
	for _, workload := range p.Workloads {
		for _, route := range workload.NormalisedRoutes() {
			if route.IsWildcard() && route.TLS == "terminate" {
				return true
			}
		}
	}
	return false
}

// Join is the injective separator rule above, exported for derived identifiers
// that live outside this file — a backup repository prefix among them.
func Join(parts ...string) string { return join(parts...) }

func join(parts ...string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "_"
		}
		out += p
	}
	return out
}

func containerName(app, component string, replica int) string {
	if replica < 1 {
		panic("container replica ordinal must be positive")
	}
	return fmt.Sprintf("%s-%s-%d", app, component, replica)
}

// restoreSuffix ends a restore drill's container name, so no service name may
// end with it.
const restoreSuffix = "-restore"

// runtimeName joins authored identifiers that are both free text, escaping an
// authored hyphen so the separator stays unambiguous.
func runtimeName(parts ...string) string {
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = strings.ReplaceAll(part, "-", "--")
	}
	return strings.Join(escaped, "-")
}

// BackupRunLock is the mutex over actual repository work for one service.
//
// It exists because Onebox's backup lock is a value written to a file and
// verified by comparing it — a protocol a systemd unit's shell cannot join. So
// scheduled units and the engine's own wal-g invocations both take this flock
// instead, which makes it the one thing serialising a timer against an operator
// running `ob backup` at the same moment.
func (n Names) BackupRunLock(service string) string {
	return path.Join(n.AppDir(), "backup", "run-"+service+".lock")
}

// BackupVerifyScript is the host-side archive check the scheduled verify unit
// runs. It lives beside the locks rather than in the runtime directory that is
// mounted into the container, because it drives docker from the host.
func (n Names) BackupVerifyScript(service string) string {
	return path.Join(n.AppDir(), "backup", "verify-"+service+".sh")
}

// BackupPushScript is the host-side base backup the scheduled backup unit
// runs. It lives beside the verify script for the same reason: it drives
// docker from the host, and it is where the unit's retry loop is written down
// rather than in a unit file that cannot bound one.
func (n Names) BackupPushScript(service string) string {
	return path.Join(n.AppDir(), "backup", "backup-"+service+".sh")
}
