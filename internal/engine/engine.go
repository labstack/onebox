// Package engine orchestrates the deploy lifecycle:
// preflight → transfer → pre-release → release → verify → finalize.
package engine

import (
	"context"
	"io"
	"os"
	"sort"
	"time"

	ctypes "github.com/compose-spec/compose-go/v2/types"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/buildinfo"
	"github.com/labstack/onebox/internal/journal"
	"github.com/labstack/onebox/internal/transport"
	"github.com/labstack/onebox/internal/ui"
)

type Options struct {
	Verbose bool
	Out     io.Writer
	// Sleep, Wait and Now are injectable for tests. Wait is the context-aware
	// form used by lifecycle polling; Sleep remains for fixed protocol delays.
	Sleep func(time.Duration)
	Wait  func(context.Context, time.Duration) error
	Now   func() time.Time
	// SecretGeneration returns a fresh opaque identifier for a secret
	// transaction. It is injectable so crash-boundary tests remain deterministic.
	SecretGeneration func() (string, error)
	// ConvergeBuffer is the bounded wait for the proxy to observe a health
	// change during the traffic-shift protocol's converged step.
	ConvergeBuffer time.Duration
	// LocalDir is the config file's directory — cwd for local hooks.
	LocalDir string
	// HTTPTimeout bounds runner-side url verify checks (default 10s).
	HTTPTimeout time.Duration
	// LockTTL is the deploy lock's freshness window on the host clock
	// (default 10m); the heartbeat touches at TTL/10.
	LockTTL time.Duration
	// NoRollback: verify failures always halt, never auto-rollback.
	NoRollback bool
	// ForceLock breaks a held, unexpired lock (prints the holder first).
	ForceLock bool
	// GitSHA and ConfigHash ride into the journal and lock metadata.
	GitSHA     string
	ConfigHash string
	// SourceCommits are the full commits this release ships, keyed by
	// component. They ride on a deploy's start record so a later rollback can
	// report what it restores.
	SourceCommits map[string]string
	// Approval fields are the exact plan-bound grant accepted by the canonical
	// execution boundary. They ride on every deploy journal record.
	ApprovalDigest string
	ApprovedBy     string
	ApprovalSource string
	ApprovalClass  string
	// AllowUnknownMigration is true only when the canonical boundary validated
	// a strong grant over a plan whose operation digest explicitly names the
	// provider/job-result-or-strong-unknown fallback.
	AllowUnknownMigration bool
	Runner                buildinfo.Runner
	// Environment selects the policy that applies to this execution. MigrationBackup
	// is produced only after the canonical boundary validates an exact plan-bound
	// receipt or explicit override.
	Environment string
	// MigrationBackupWasRequired is persisted from the original executable
	// plan so resume cannot weaken the gate by reading a newer environment
	// policy that no longer requires evidence.
	MigrationBackupWasRequired bool
	MigrationBackup            *journal.MigrationBackupEvidence
	// Progress receives redaction-safe lifecycle transitions for structured
	// adapters. Detailed command failures remain on the trusted local path.
	Progress func(phase, status, message string)
	// DeployPrecondition runs after this runner owns the lock and fence but
	// before any journaled deployment effect. State-bound adapters use it to
	// close the observation-to-lock race.
	DeployPrecondition func(context.Context, *Engine) error
	// WorkloadPlans are the sealed per-workload actions approved for this
	// deployment. An absent entry preserves the historical release behavior.
	WorkloadPlans map[string]WorkloadPlan
	// ExpectedProxyAction is the proxy plan line approved for this deployment.
	ExpectedProxyAction string
	// UI is the output layer; built from Out+Verbose when unset (cmd shares
	// one instance so the command log and narrative interleave in order).
	UI *ui.UI
}

type Engine struct {
	// Spec is what the author declared; Compose is what Compose parsed from
	// the rendered runtime. Both are named for their source so that "project"
	// never stands for two different things in this package.
	Spec *app.Resolved
	// flockProbed/flockPresent cache whether the target has flock, which every
	// wal-g invocation needs to know and which cannot change mid-operation.
	flockProbed          bool
	flockPresent         bool
	scheduleFlockProbed  bool
	scheduleFlockPresent bool
	// triggerUnitProbed/triggerUnitPresent cache whether the host's systemd
	// tells a timer activation from a manual one (TRIGGER_UNIT, systemd 252).
	triggerUnitProbed  bool
	triggerUnitPresent bool
	Compose            *ctypes.Project
	T                  transport.Transport
	Opts               Options
	ui                 *ui.UI

	// fenceVal is "<deploy-id> <epoch>" once WriteFence has stamped the host;
	// mutate() guards every mutating command with it.
	fenceVal      string
	lockVal       string
	hostLockVal   string
	hostLockToken string
	// Backup locks are per-service and may only be acquired while this
	// engine owns the application lock. Exact lock and fence values make stale
	// lifecycle runners fail closed after takeover.
	backupLockVals  map[string]string
	backupFenceVals map[string]string
	// gateOpen is the explicit no-effect result; rollbackCovered also includes
	// the interrupted deploy's typed policy promises. Resume restores both from
	// the journal. They are closed by default — fail safe.
	gateOpen        bool
	rollbackCovered bool // aggregate explicit/policy coverage for every effect attempt
	jobResults      map[string]journal.JobResultEvidence
	// journalPredecessor is the release the interrupted operation recorded as
	// its predecessor. Finalize compares it with the serving manifest, which by
	// then has replaced the current pointer — so the live host can no longer
	// say which release this operation actually superseded.
	journalPredecessor string
}

func New(a *app.Resolved, c *ctypes.Project, t transport.Transport, o Options) *Engine {
	if o.Out == nil {
		o.Out = os.Stdout
	}
	// The resolved project already knows which environment it describes.
	if o.Environment == "" && a != nil {
		o.Environment = a.Env
	}
	if o.Sleep == nil {
		o.Sleep = time.Sleep
	}
	if o.Wait == nil {
		o.Wait = func(ctx context.Context, d time.Duration) error {
			if d <= 0 {
				return ctx.Err()
			}
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.SecretGeneration == nil {
		o.SecretGeneration = randomSecretGeneration
	}
	if o.ConvergeBuffer == 0 {
		o.ConvergeBuffer = 3 * time.Second
	}
	if o.HTTPTimeout == 0 {
		o.HTTPTimeout = 10 * time.Second
	}
	if o.UI == nil {
		o.UI = ui.New(o.Out, o.Verbose)
	}
	if o.Runner.Version == "" {
		o.Runner = buildinfo.CurrentRunner()
	}
	return &Engine{Spec: a, Compose: c, T: t, Opts: o, ui: o.UI}
}

func (e *Engine) logf(format string, a ...any) {
	e.ui.Infof(format, a...)
}

func (e *Engine) warnf(format string, a ...any) {
	e.ui.Warnf(format, a...)
}

func (e *Engine) progress(phase, status, message string) {
	if e.Opts.Progress != nil {
		e.Opts.Progress(phase, status, message)
	}
}

// sleepBusy is a labeled Sleep — the deliberate protocol waits (converge
// windows, drain bleeds) show as a spinner instead of dead air.
func (e *Engine) sleepBusy(label string, d time.Duration) {
	if d <= 0 {
		return
	}
	_, stop := e.ui.Busy(label)
	e.Opts.Sleep(d)
	stop()
}

// sortedNames orders a map's keys so every loop over declared registries,
// services or workloads visits them in the same sequence on every run. A
// deploy that changes shape because Go randomised a map iteration is not
// reproducible.
func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
