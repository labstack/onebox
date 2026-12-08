package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/labstack/onebox/internal/app"
)

const (
	handoffActive  = "active"
	handoffStandby = "standby"
)

func handoffExec(id, script string) string {
	return "docker exec --user 0 " + id + " sh -c " + q(script)
}

// prepareHandoff establishes a readable marker before the predecessor loses
// traffic. A restarted or re-adopted container keeps its saved role.
func (e *Engine) prepareHandoff(ctx context.Context, id string) error {
	file := app.HandoffRoleFile
	script := "if [ -e " + file + " ]; then grep -qxE 'active|standby' " + file + "; else " + writeHandoffRole(handoffStandby) + "; fi"
	return e.mutateChecked(ctx, "prepare handoff role for "+id, handoffExec(id, script))
}

func writeHandoffRole(role string) string {
	file := app.HandoffRoleFile
	return "tmp=" + file + ".$$ && umask 022 && printf '%s\\n' " + role + " > \"$tmp\" && chmod 0644 \"$tmp\" && mv -f \"$tmp\" " + file
}

func (e *Engine) handoffRole(ctx context.Context, id string) (string, error) {
	file := app.HandoffRoleFile
	read := "if [ -e " + file + " ]; then cat " + file + "; else printf standby; fi"
	result, err := e.T.Run(ctx, handoffExec(id, read))
	if err != nil {
		return "", err
	}
	if role := strings.TrimSpace(result.Stdout); result.ExitCode == 0 && (role == handoffStandby || role == handoffActive) {
		return role, nil
	}
	return "", fmt.Errorf("cannot read handoff role of container %s", id)
}

func (e *Engine) activateHandoff(ctx context.Context, workload, releaseID, generation string) error {
	candidates, err := e.newcomerIDs(ctx, workload, releaseID, generation)
	if err != nil {
		return err
	}
	if len(candidates) != 1 {
		return fmt.Errorf("handoff %s: found %d running candidates; expected one", workload, len(candidates))
	}

	// A previous runner may have stopped a predecessor but disconnected
	// before removing it. Remove such containers before testing exclusivity.
	stopped, err := e.stoppedReplicaIDs(ctx, workload)
	if err != nil {
		return err
	}
	id := candidates[0]
	for _, predecessor := range stopped {
		if predecessor == id {
			return fmt.Errorf("handoff %s: candidate %s stopped before activation", workload, id)
		}
		if err := e.removeRollContainer(ctx, "remove stopped predecessor "+predecessor, predecessor, rollRemoval{force: true, pruneRoleVolume: true}); err != nil {
			return err
		}
	}
	all, err := e.replicaIDsAnyState(ctx, workload)
	if err != nil {
		return err
	}
	if len(all) != 1 || all[0] != id {
		return fmt.Errorf("handoff %s: cannot confirm removal of all predecessors", workload)
	}
	if err := e.mutateChecked(ctx, "activate handoff role for "+id, handoffExec(id, writeHandoffRole(handoffActive))); err != nil {
		return err
	}
	e.logf("handoff %s: %s is active", workload, id)
	return nil
}

// A legacy workload starts active. Remove any handoff containers before it
// starts, including their private role volumes.
func (e *Engine) retireHandoffsBeforeLegacyStart(ctx context.Context, workload string) error {
	result, err := e.T.Run(ctx, "docker container ls -aq --filter label="+app.HandoffLabel+"=true"+
		" --filter label=com.docker.compose.project="+q(e.Spec.Name)+
		" --filter label=com.docker.compose.service="+q(workload))
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("list handoff containers for %s (exit %d): %s", workload, result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	ids, err := splitIDs(result.Stdout)
	if err != nil {
		return err
	}
	for _, id := range ids {
		e.logf("%s: retiring handoff container %s before starting the legacy workload", workload, id)
		if err := e.stopHandoffContainer(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) stopHandoffContainer(ctx context.Context, id string) error {
	state, err := e.stateOf(ctx, id)
	if err != nil {
		return err
	}
	switch state {
	case "created", "exited", "dead":
		return e.removeRollContainer(ctx, "remove stopped handoff container "+id, id, rollRemoval{force: true, pruneRoleVolume: true})
	default:
		// Let Docker use the predecessor's own stop signal and timeout,
		// baked into the container at creation by its release.
		if err := e.mutateChecked(ctx, "stop handoff container "+id, "docker stop "+id); err != nil {
			return err
		}
		return e.removeRollContainer(ctx, "remove handoff container "+id, id, rollRemoval{pruneRoleVolume: true})
	}
}

var anonymousVolumeName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// handoffVolume identifies the anonymous role mount before deleting its
// container. Legacy workloads and image-declared volumes carry their own data.
func (e *Engine) handoffVolume(ctx context.Context, id string) string {
	template := `{{if eq (index .Config.Labels "` + app.HandoffLabel + `") "true"}}` +
		`{{range .Mounts}}{{if and (eq .Destination "` + app.HandoffDirectory + `") (eq .Type "volume")}}{{.Name}}{{end}}{{end}}{{end}}`
	result, err := e.T.Run(ctx, "docker inspect -f "+q(template)+" "+id)
	if err != nil || result.ExitCode != 0 {
		e.warnf("%s: could not identify its handoff role volume", id)
		return ""
	}
	name := strings.TrimSpace(result.Stdout)
	if anonymousVolumeName.MatchString(name) {
		return name
	}
	return ""
}

func observedActiveHandoff(containers []svcContainer) bool {
	return len(containers) == 1 && containers[0].health == "healthy" && containers[0].handoffRole == handoffActive
}

func (e *Engine) verifyHandoffWorkloads(ctx context.Context) error {
	var observed map[string][]svcContainer
	for _, name := range e.Spec.ReleaseOrder() {
		if e.Spec.Workloads[name].Mode() != "handoff" {
			continue
		}
		if observed == nil {
			var err error
			observed, err = e.projectContainers(ctx)
			if err != nil {
				return err
			}
		}
		if !observedActiveHandoff(observed[name]) {
			return fmt.Errorf("handoff %s: no single healthy active container confirmed", name)
		}
	}
	return nil
}
