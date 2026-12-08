package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/labstack/onebox/internal/app"
)

func (e *Engine) composeCmd(remoteComposePath string) string {
	return e.composeCmdForProject(remoteComposePath, path.Dir(remoteComposePath))
}

// composeCmdForProject makes the base for every relative path in a rendered
// Compose document explicit. Usually the document lives in the release root,
// but secret-generation candidates live below it while deliberately retaining
// release-relative paths so the same document can be committed in place.
func (e *Engine) composeCmdForProject(remoteComposePath, remoteProjectDir string) string {
	cmd := "docker compose -p " + e.Spec.Name + " --project-directory " + q(remoteProjectDir) + " -f " + q(remoteComposePath)
	// The same files that fed interpolation when the document was parsed feed
	// it again when Compose reads it here. Without them a `${VAR}` carried in
	// verbatim from a referenced Compose source resolves to empty on the
	// target while it resolved to a value at plan time — the document would
	// then mean something different in the place it actually runs.
	//
	// Compose applies repeated --env-file in order, later winning, which is
	// the order the project declares them in.
	if e.Spec.Runtime != nil {
		for _, entry := range e.Spec.Runtime.EnvFiles {
			// An encrypted entry is staged only when a workload resolves it, so
			// naming one here unconditionally passes `--env-file` for a file
			// that may never have been written and fails the whole invocation.
			// Interpolation is fed by the plaintext entries either way.
			if entry.Encrypted() {
				continue
			}
			cmd += " --env-file " + q(path.Join(remoteProjectDir, entry.StagedPath()))
		}
	}
	return cmd
}

// newcomerIDs finds RUNNING containers of a specific release — the onebox.release
// label render injects is what makes resume possible. Running-only is what the
// surge loop needs: a newcomer that exited has not converged, and counting it
// toward the desired count would end the roll with a dead replica.
func (e *Engine) newcomerIDs(ctx context.Context, svc, releaseID, generation string) ([]string, error) {
	return e.newcomerIDsWith(ctx, svc, releaseID, generation, false)
}

// newcomerIDsAnyState also finds newcomers that are no longer running. Only the
// post-scale detection wants this: a container that started and immediately
// exited is still the container the scale-up produced, and reporting it as "no
// new container" both hides the real cause and leaves it behind for the next
// scale-up to count.
func (e *Engine) newcomerIDsAnyState(ctx context.Context, svc, releaseID, generation string) ([]string, error) {
	return e.newcomerIDsWith(ctx, svc, releaseID, generation, true)
}

// generation narrows a newcomer further than the release label can. Rotating a
// secret replaces containers WITHIN one release, so every container in that
// roll — old and new — carries the same onebox.release. Only the generation label
// tells them apart, and without it the first pass would adopt the containers it
// is supposed to replace.
func (e *Engine) newcomerIDsWith(ctx context.Context, svc, releaseID, generation string, anyState bool) ([]string, error) {
	ps := "docker ps -q"
	if anyState {
		ps = "docker ps -aq"
	}
	filters := " --filter label=com.docker.compose.project=" + q(e.Spec.Name) +
		" --filter label=com.docker.compose.service=" + q(svc) +
		" --filter label=onebox.release=" + q(releaseID)
	if generation != "" {
		filters += " --filter label=onebox.secret-generation=" + q(generation)
	}
	res, err := e.T.Run(ctx, ps+filters)
	if err != nil {
		return nil, err
	}
	// An unchecked failure here reads as an empty list, which the surge loop
	// reports as "scale up produced no new container" — the true cause hidden
	// behind a claim about Compose.
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("docker ps for newcomers of service %q failed (exit %d): %s",
			svc, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return splitIDs(res.Stdout)
}

// stoppedReplicaIDs lists the service's containers that `docker ps` hides but
// Compose still counts: exited, created and dead. Restarting and paused
// containers are listed by `docker ps`, so they are already in cur.
func (e *Engine) stoppedReplicaIDs(ctx context.Context, svc string) ([]string, error) {
	res, err := e.T.Run(ctx,
		"docker ps -aq --filter label=com.docker.compose.project="+q(e.Spec.Name)+
			" --filter label=com.docker.compose.service="+q(svc)+
			" --filter status=exited --filter status=created --filter status=dead")
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("docker ps -a for service %q failed (exit %d): %s",
			svc, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return splitIDs(res.Stdout)
}

// RollRole rolls a role to its desired replica count of the new release with
// zero downtime using the traffic-shift protocol: join →
// converged → drain → converged → bleed → SIGTERM → remove). It surges ONE new
// replica at a time, waits it healthy, retires one old, and hands the newcomer
// a clean slot name — never compose's <project>-<svc>-<n> default. Repeats until
// every replica is the new release. Resume-aware: already-running newcomers of
// this release are adopted, not duplicated.
func (e *Engine) RollRole(ctx context.Context, roleName, remoteComposePath string) error {
	projectDir := filepath.Dir(remoteComposePath)
	return e.rollRoleForRelease(ctx, roleName, remoteComposePath, projectDir, filepath.Base(projectDir), "")
}

// rollRoleForRelease is the same protocol with an explicit Compose project
// directory and release identity, and an optional secret generation that
// identifies the newcomers. Secret-generation Compose files live below a
// release, so deriving either from their parent directory would resolve
// release-relative files below the generation and mistake the opaque generation
// for the release label — the same reason recreateRoleForRelease exists.
func (e *Engine) rollRoleForRelease(ctx context.Context, roleName, remoteComposePath, remoteProjectDir, releaseID, generation string) error {
	role := e.Spec.Workloads[roleName]
	svc := roleName
	cc := e.composeCmdForProject(remoteComposePath, remoteProjectDir)
	desired := role.Count()
	handoff := role.Mode() == "handoff"
	within, pollEvery := role.ReadyTiming()
	update, stop := e.ui.Progress(roleName+" "+role.Mode(), desired)
	defer stop()

	pulled := false
	// Each pass converges by one step: add a missing new replica, or retire a
	// surplus/old one. The guard bounds a pathological non-converging loop.
	for guard := 0; ; guard++ {
		news, err := e.newcomerIDs(ctx, svc, releaseID, generation)
		if err != nil {
			return err
		}
		cur, err := e.containerIDs(ctx, svc)
		if err != nil {
			return err
		}
		if handoff && len(news) > 1 {
			return fmt.Errorf("role %s: found multiple handoff candidates; cannot establish a single holder", roleName)
		}
		olds := subtract(cur, news)
		// A running newcomer alone is not a completed replacement: its old
		// replica must have drained and retired too. Reserve the final segment
		// until slot assignment has succeeded, including when resuming a roll.
		completed := min(len(news), max(0, desired-len(olds)), max(0, desired-1))
		update(completed, "inspecting replicas")
		if guard > 4*(desired+len(olds))+8 {
			return fmt.Errorf("role %s: roll did not converge (news=%d olds=%d)", roleName, len(news), len(olds))
		}

		if len(news) >= desired && len(olds) == 0 {
			if len(news) == desired {
				if err := e.admitNewcomers(ctx, roleName, role, news, within, pollEvery); err != nil {
					return err
				}
				break
			}
			if err := e.admitNewcomers(ctx, roleName, role, news[:desired], within, pollEvery); err != nil {
				return err
			}
			// surplus new replicas (count reduced) — drain one down to desired
			update(completed, "retiring surplus replica")
			if err := e.retireContainer(ctx, roleName, role, news[desired], pollEvery); err != nil {
				return err
			}
			continue
		}

		// surge one new replica if we still need more of the new release
		if len(news) < desired {
			if !pulled {
				update(completed, "checking image")
				if err := e.pullBeforeRelease(ctx, svc, cc); err != nil {
					return err
				}
				pulled = true
			}
			// Compose counts every container of the service toward --scale,
			// running or not, and stop-and-removes whatever it then considers
			// surplus. So --scale len(cur)+1 against stopped replicas creates
			// nothing, deletes containers this roll never chose, and restarts a
			// survivor on the old image. Clear them first: this workload is
			// being replaced, and a stopped replica carries no traffic to
			// protect. A stopped container of the release being rolled TO is a
			// failed newcomer this loop would have removed anyway.
			stopped, err := e.stoppedReplicaIDs(ctx, svc)
			if err != nil {
				return err
			}
			for _, id := range stopped {
				e.logf("%s: removing stopped replica %s (compose counts it toward --scale)",
					roleName, id[:min(12, len(id))])
				if err := e.removeRollContainer(ctx, "remove stopped replica "+id, id, rollRemoval{force: true, pruneRoleVolume: handoff}); err != nil {
					return err
				}
			}
			known := idSet(news)
			scale := len(cur) + 1
			update(completed, fmt.Sprintf("starting replica %d", len(news)+1))
			if res, err := e.mutate(ctx, fmt.Sprintf("%s up -d --no-deps --no-recreate --scale %s=%d %s", cc, svc, scale, svc)); err != nil {
				return err
			} else if res.ExitCode != 0 {
				return fmt.Errorf("up --scale %s: %s", svc, res.Stderr)
			}
			after, err := e.newcomerIDsAnyState(ctx, svc, releaseID, generation)
			if err != nil {
				return err
			}
			newID := ""
			for _, id := range after {
				if !known[id] {
					newID = id
					break
				}
			}
			if newID == "" {
				return fmt.Errorf("role %s: scale up produced no new container", roleName)
			}
			// strip the <project>-<svc>-<n> name immediately so the project
			// prefix never appears; a transient name until it takes a slot.
			if err := e.renameContainer(ctx, newID, e.names().TransientContainer(roleName)); err != nil {
				return err
			}
			// join: the newcomer becomes a routable endpoint via its healthcheck
			update(completed, fmt.Sprintf("replica %d healthcheck", len(news)+1))
			if err := e.waitHealth(ctx, newID, "healthy", within, pollEvery); err != nil {
				e.logf("join failed for %s — removing new container, existing keep serving", roleName)
				cleanupErr := e.removeRollContainer(ctx, "remove unhealthy newcomer "+newID, newID, rollRemoval{force: true, pruneRoleVolume: handoff})
				return errors.Join(fmt.Errorf("role %s: new container never became healthy: %w", roleName, err), cleanupErr)
			}
			if handoff {
				if err := e.prepareHandoff(ctx, newID); err != nil {
					cleanupErr := e.removeRollContainer(ctx, "remove unprepared newcomer "+newID, newID, rollRemoval{force: true, pruneRoleVolume: handoff})
					return errors.Join(fmt.Errorf("role %s: %w", roleName, err), cleanupErr)
				}
			}
			if e.routeGated(role) {
				if err := e.awaitRouting(ctx, roleName, role, newID, true, pollEvery); err != nil {
					e.logf("join failed for %s — removing new container, existing keep serving", roleName)
					cleanupErr := e.removeRollContainer(ctx, "remove unrouted newcomer "+newID, newID, rollRemoval{force: true, pruneRoleVolume: handoff})
					return errors.Join(fmt.Errorf("role %s: %w", roleName, err), cleanupErr)
				}
			}
			news = append(news, newID)
		}

		// retire one old, freeing its slot for the newcomer just added
		if len(olds) > 0 {
			if err := e.admitNewcomers(ctx, roleName, role, news, within, pollEvery); err != nil {
				return err
			}
			update(completed, "retiring old replica")
			if err := e.retireContainer(ctx, roleName, role, olds[0], pollEvery); err != nil {
				return err
			}
		}

		// hand clean slot names to any new container that doesn't have one yet
		update(completed, "assigning replica slots")
		if err := e.reslot(ctx, svc, releaseID, generation, desired); err != nil {
			return err
		}
	}
	if err := e.reslot(ctx, svc, releaseID, generation, desired); err != nil {
		return err
	}
	if handoff {
		if err := e.activateHandoff(ctx, svc, releaseID, generation); err != nil {
			return err
		}
	}
	update(desired, "replicas converged")
	return nil
}

// admitNewcomers checks replacements without removing adopted containers on failure.
func (e *Engine) admitNewcomers(ctx context.Context, workload string, role app.Workload, ids []string, within, pollEvery time.Duration) error {
	for _, id := range ids {
		if err := e.waitHealth(ctx, id, "healthy", within, pollEvery); err != nil {
			return err
		}
		if role.Mode() == "handoff" {
			if err := e.prepareHandoff(ctx, id); err != nil {
				return err
			}
		}
		if e.routeGated(role) {
			if err := e.awaitRouting(ctx, workload, role, id, true, pollEvery); err != nil {
				return err
			}
		}
	}
	return nil
}

// retireContainer drains one container out of rotation (poison its health so the
// proxy drops it BEFORE any signal), waits the drain, optionally bleeds long
// connections, then stops and removes it.
func (e *Engine) retireContainer(ctx context.Context, workload string, role app.Workload, id string, pollEvery time.Duration) error {
	e.sleepBusy("converge (proxy observes the newcomer)", e.Opts.ConvergeBuffer)

	// Poisoning health is what takes the container out of rotation before any
	// signal reaches it. A check that cannot read the drain file — an exec-list
	// check in an image with no shell — can never flip, so waiting for it would
	// burn the whole budget and then stop a container the proxy is still using.
	// Saying so is better than a warning that reads like a fault.
	guarded, probeEvery, probeRetries, err := e.bakedHealthcheck(ctx, id)
	if err != nil {
		return err
	}
	if !guarded {
		if role.Mode() == "handoff" && e.routeGated(role) {
			// A legacy image might lack a drain guard. In that case we can
			// retire it safely once the proxy already excludes it.
			if err := e.awaitRouting(ctx, workload, role, id, false, pollEvery); err != nil {
				return fmt.Errorf("handoff %s: predecessor cannot be drain-guarded: %w", workload, err)
			}
		}
		e.logf("%s: health check cannot be drain-guarded (no shell in the image); "+
			"relying on the converge buffer alone", id[:min(12, len(id))])
		e.sleepBusy("converge (proxy drops the container)", e.Opts.ConvergeBuffer)
		return e.stopAndRemove(ctx, role, id)
	}
	if err := e.mutateChecked(ctx, "mark container "+id+" draining", "docker exec "+id+" touch "+app.DrainFile); err != nil {
		return err
	}
	// Budget the drain wait off the ACTUAL flip cost — this container's own
	// retries × its own probe interval — plus two probes of slack, so raising
	// retries cannot make the flip exceed the budget. Timing out here SIGTERMs
	// a container the proxy may still be routing to, which is what the budget
	// exists to prevent.
	//
	// Both numbers come from the container, not from the spec: the spec
	// describes what is being started, while this is what is being drained. Nor
	// is either the poll cadence, which is only how often Onebox runs `docker
	// inspect` — a local query. Budgeting a container-side flip against a local
	// query's cadence is what made the budget expire before the flip could
	// happen at all.
	drainBudget := time.Duration(probeRetries+2) * probeEvery
	if err := e.waitHealth(ctx, id, "unhealthy", drainBudget, pollEvery); err != nil {
		e.warnf("container never reported unhealthy (%v); proceeding after buffer", err)
	}
	if e.Spec.Proxy.Managed {
		if err := e.awaitRouting(ctx, workload, role, id, false, pollEvery); err != nil {
			return err
		}
	}
	e.sleepBusy("converge (proxy drops the drained container)", e.Opts.ConvergeBuffer)

	if wait := role.DrainWait(); role.Drain != nil && role.Drain.Wait != "" && wait > 0 {
		if sig := role.DrainSignal(); sig != "TERM" {
			if err := e.mutateChecked(ctx, "signal draining container "+id, "docker kill --signal="+sig+" "+id); err != nil {
				return err
			}
		}
		e.sleepBusy("drain wait ("+wait.String()+")", wait)
	}

	return e.stopAndRemove(ctx, role, id)
}

// stopAndRemove is the end of a retirement: SIGTERM with the workload's grace,
// then removal.
func (e *Engine) stopAndRemove(ctx context.Context, role app.Workload, id string) error {
	if res, err := e.mutate(ctx, fmt.Sprintf("docker stop -t %d %s", role.StopGraceSeconds(), id)); err != nil {
		return err
	} else if res.ExitCode != 0 {
		return fmt.Errorf("stop %s: %s", id, res.Stderr)
	}
	return e.removeRollContainer(ctx, "remove container "+id, id, rollRemoval{pruneRoleVolume: role.Mode() == "handoff"})
}

type rollRemoval struct {
	force           bool
	pruneRoleVolume bool
}

func (e *Engine) removeRollContainer(ctx context.Context, action, id string, removal rollRemoval) error {
	var roleVolume string
	if removal.pruneRoleVolume {
		roleVolume = e.handoffVolume(ctx, id)
	}
	cmd := "docker rm"
	if removal.force {
		cmd += " -f"
	}
	if err := e.mutateChecked(ctx, action, cmd+" "+id); err != nil {
		return err
	}
	if roleVolume != "" {
		if err := e.mutateChecked(ctx, "remove handoff role volume", "docker volume rm "+roleVolume); err != nil {
			e.warnf("%s: %v", id, err)
		}
	}
	return nil
}

// bakedHealthcheck is the healthcheck a running container was CREATED with,
// which is the only one that governs how it behaves now. A healthcheck is baked
// in at creation, so the spec being deployed describes the containers being
// started, never the ones being drained: reading it from the container is what
// makes the drain budget survive a change to the probe timing — including a
// change to Onebox's own default, which no operator asked for and would
// otherwise strand every replica of the first deploy after an upgrade.
//
// Omitted fields mean the runtime's defaults, not zero.
func (e *Engine) bakedHealthcheck(ctx context.Context, id string) (guarded bool, interval time.Duration, retries int, err error) {
	res, err := e.T.Run(ctx, "docker inspect -f '{{json .Config.Healthcheck}}' "+id)
	if err != nil {
		return false, 0, 0, err
	}
	if res.ExitCode != 0 {
		return false, dockerDefaultHealthInterval, dockerDefaultHealthRetries, nil
	}
	guarded = strings.Contains(res.Stdout, app.DrainFile)
	var baked struct {
		Interval int64 `json:"Interval"`
		Retries  int   `json:"Retries"`
	}
	interval, retries = dockerDefaultHealthInterval, dockerDefaultHealthRetries
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &baked); err == nil {
		// Clamped, because these come from a container rather than from a
		// validated project: one created by an older runner can carry values
		// that were never bounded, and a budget wrapped negative by them
		// expires instantly — stopping a container the proxy may still be
		// routing to, which is the failure this budget exists to prevent.
		if baked.Interval > 0 && time.Duration(baked.Interval) <= maxBakedHealthInterval {
			interval = time.Duration(baked.Interval)
		}
		if baked.Retries > 0 && baked.Retries <= maxBakedHealthRetries {
			retries = baked.Retries
		}
	}
	return guarded, interval, retries, nil
}

// The runtime's own defaults, applied when a healthcheck omits the field. They
// are the values a container created by an older Onebox is running with.
const (
	dockerDefaultHealthInterval = 30 * time.Second
	dockerDefaultHealthRetries  = 3
	// Ceilings for what a container reports, matching what the project file is
	// allowed to declare.
	maxBakedHealthInterval = 7 * 24 * time.Hour
	maxBakedHealthRetries  = 1000
)

// reslot gives each new-release container a clean, stable slot name: the plain
// <app>-<component>-1..<app>-<component>-N for every replica count.
// A slot still held by an old container counts as taken, so names never clash;
// as olds retire their slots free and the next reslot fills them.
func (e *Engine) reslot(ctx context.Context, svc, releaseID, generation string, desired int) error {
	news, err := e.newcomerIDs(ctx, svc, releaseID, generation)
	if err != nil {
		return err
	}
	all, err := e.replicaIDsAnyState(ctx, svc)
	if err != nil {
		return err
	}
	slots := e.slotNames(svc, desired)
	slotSet := map[string]bool{}
	for _, s := range slots {
		slotSet[s] = true
	}
	newSet := idSet(news)
	nameByID := map[string]string{}
	taken := map[string]bool{}
	for _, id := range all {
		n, err := e.nameOf(ctx, id)
		if err != nil {
			return err
		}
		nameByID[id] = n
		if slotSet[n] {
			taken[n] = true
		}
	}
	for _, id := range all {
		if !newSet[id] || slotSet[nameByID[id]] {
			continue // not ours, or already correctly slotted
		}
		target := ""
		for _, s := range slots {
			if !taken[s] {
				target = s
				break
			}
		}
		if target == "" {
			continue // no free slot yet (an old still holds it)
		}
		if err := e.mutateChecked(ctx, "rename container "+id, "docker rename "+id+" "+target); err != nil {
			return err
		}
		taken[target] = true
	}
	return nil
}

// renameContainer gives a newcomer its temporary application-scoped name.
func (e *Engine) renameContainer(ctx context.Context, id, name string) error {
	if cur, err := e.nameOf(ctx, id); err != nil {
		return err
	} else if cur == name {
		return nil
	}
	return e.mutateChecked(ctx, "rename container "+id, "docker rename "+id+" "+name)
}

// nameOf returns a container's name without the leading slash docker reports.
func (e *Engine) nameOf(ctx context.Context, id string) (string, error) {
	res, err := e.T.Run(ctx, "docker inspect -f '{{.Name}}' "+id)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(res.Stdout), "/"), nil
}

// slotNames is the target name set, from the naming contract.
//
// It is the contract's names and not Compose's, and not a local invention
// either. Preflight checks the contract's names for collisions with containers
// Onebox does not own — anything else the operator runs on the host — so a
// rollout that used different ones would be checking for collisions it then
// does not create, and creating collisions it never checked.
func (e *Engine) slotNames(workload string, desired int) []string {
	n := e.names()
	out := make([]string, desired)
	for i := range out {
		out[i] = n.Container(workload, i+1)
	}
	return out
}

// names resolves the derived-name contract for the environment being executed.
func (e *Engine) names() app.Names { return e.Spec.NamesFor(e.Opts.Environment) }

// Names is the resolved layout for this environment: the one authority for
// where anything belonging to this application lives on the target.
func (e *Engine) Names() app.Names { return e.names() }

func idSet(ids []string) map[string]bool {
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func subtract(all, remove []string) []string {
	drop := map[string]bool{}
	for _, r := range remove {
		drop[r] = true
	}
	var out []string
	for _, a := range all {
		if !drop[a] {
			out = append(out, a)
		}
	}
	return out
}

func (e *Engine) waitHealth(ctx context.Context, id, want string, budget, interval time.Duration) error {
	deadline := e.Opts.Now().Add(budget)
	label := fmt.Sprintf("waiting %.12s → %s", id, want)
	update, stop := e.ui.Busy(label)
	defer stop()
	for {
		h, err := e.healthOf(ctx, id)
		if err != nil {
			return err
		}
		if h == want {
			return nil
		}
		update(label + " · " + h)
		// A container that has exited will not report a different health
		// status later, so waiting out the budget only delays the same answer
		// with a worse message.
		if state, err := e.stateOf(ctx, id); err != nil {
			return err
		} else if state == "exited" || state == "dead" {
			if why := e.healthDiagnosis(ctx, id); why != "" {
				return fmt.Errorf("container %s exited before becoming %s: %s", id, want, why)
			}
			return fmt.Errorf("container %s exited before becoming %s (last health: %s)", id, want, h)
		}
		if h == "none" && want == "healthy" {
			return fmt.Errorf("container %s has no healthcheck, and rolling waits for one — declare health: on the workload, or strategy: recreate", id)
		}
		if e.Opts.Now().After(deadline) {
			if why := e.healthDiagnosis(ctx, id); why != "" {
				return fmt.Errorf("timeout waiting for %s to be %s: %s", id, want, why)
			}
			return fmt.Errorf("timeout waiting for %s to be %s (last: %s)", id, want, h)
		}
		e.Opts.Sleep(interval)
	}
}

// pullPolicyFor is the workload's declared `image.pull`, defaulted by the
// loader to "missing".
func (e *Engine) pullPolicyFor(roleName string) string {
	if e.Spec == nil || e.Spec.Spec == nil {
		return "missing"
	}
	role, ok := e.Spec.Workloads[roleName]
	if !ok || role.Image == nil || role.Image.Pull == "" {
		return "missing"
	}
	return role.Image.Pull
}

// pullBeforeRelease fetches the workload image unless it does not need
// fetching.
//
// `image.pull` was a schema key the loader defaulted, validation checked and
// the reference documented — and nothing read. Every release ran
// `docker compose pull` for every workload on every deploy, including for an
// image already pinned by digest and already on the host, which is a request to
// the registry that cannot change the outcome. A rate-limited registry then
// failed a deploy that had nothing to fetch, and a project declaring
// `pull: never` was pulled from anyway.
//
// always: fetch. never: do not, and let the release fail on a missing image
// rather than reaching out. missing (the default): fetch only what the host
// does not already hold, which for a digest-pinned image is an exact answer.
func (e *Engine) pullBeforeRelease(ctx context.Context, roleName, composeCommand string) error {
	policy := e.pullPolicyFor(roleName)
	if policy == "never" {
		return nil
	}
	// A nil Compose means nothing has been rendered to compare against, so the
	// only safe answer is to pull.
	if policy == "missing" && e.Compose != nil {
		service, ok := e.Compose.Services[roleName]
		if ok && containsDigest(service.Image) {
			held, err := e.imagePresentByDigest(ctx, service.Image)
			if err != nil {
				return err
			}
			if held {
				return nil
			}
		}
	}
	res, err := e.mutate(ctx, composeCommand+" pull --quiet "+roleName)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("pull %s: %s", roleName, res.Stderr)
	}
	return nil
}

// plannedPullLine is what pullBeforeRelease will do, for the plan preview. It
// answers from the plan's own resolved images rather than probing the host: the
// plan is already bound to those digests, and a preview that reached out would
// be doing the work it is describing.
func (e *Engine) plannedPullLine(roleName, composeCommand string) string {
	if e.pullPolicyFor(roleName) == "never" {
		return ""
	}
	return "  " + composeCommand + " pull --quiet " + roleName
}
