package engine

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/transport"
)

func TestHandoffWaitsForPredecessorRemoval(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resume    bool
		stopped   bool
		removeErr bool
		stillSeen bool
		noRoute   bool
		wantErr   string
	}{
		{name: "normal"},
		{name: "resume after predecessor stopped", resume: true, stopped: true},
		{name: "predecessor removal failed", removeErr: true, wantErr: "remove container OLD1"},
		{name: "predecessor remains after removal", stillSeen: true, wantErr: "cannot confirm removal"},
		{name: "standby not published", noRoute: true, wantErr: "did not publish"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			role := cfg.Workloads["web"]
			role.Strategy = "handoff"
			if tc.noRoute {
				cfg.Proxy.Managed = true
				role.Routes = []app.Route{{Port: 8080}}
			}
			cfg.Workloads["web"] = role
			old, stopped := []string{"OLD1"}, []string(nil)
			if tc.stopped {
				old, stopped = nil, old
			}
			f := replicaFakeWithStopped(1, old, map[string]string{"OLD1": "sample-web-1"}, tc.resume, stopped)
			base := f.Dynamic
			f.Dynamic = func(cmd string) (transport.Result, bool) {
				switch {
				case tc.noRoute && strings.Contains(cmd, ".NetworkSettings.Networks"):
					return transport.Result{Stdout: "10.0.0.2"}, true
				case tc.noRoute && strings.HasPrefix(cmd, "cat "):
					return transport.Result{Stdout: "http: {}"}, true
				case tc.removeErr && cmd == "docker rm OLD1":
					return transport.Result{ExitCode: 1, Stderr: "removal failed"}, true
				case tc.stillSeen && strings.HasPrefix(cmd, "docker ps -aq") &&
					!strings.Contains(cmd, "status=exited") && !strings.Contains(cmd, "onebox.release="):
					return transport.Result{Stdout: "OLD1\nNEW1\n"}, true
				case strings.HasPrefix(cmd, "docker exec --user 0 NEW1 "):
					return transport.Result{}, true
				}
				return base(cmd)
			}
			clock := &virtualClock{}
			e := New(cfg, testProject(t), f, Options{
				Out:   io.Discard,
				Sleep: clock.sleep,
				Now:   clock.now,
				Wait: func(ctx context.Context, delay time.Duration) error {
					clock.sleep(delay)
					return ctx.Err()
				},
			})
			err := e.RollRole(context.Background(), "web", "/var/lib/onebox/app/releases/R1/compose.yaml")
			commands := strings.Join(f.Commands, "\n")
			promotion := strings.Index(commands, "active >")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || promotion >= 0 {
					t.Fatalf("wanted failure without promotion, got %v\n%s", err, commands)
				}
				if tc.noRoute && strings.Contains(commands, "docker stop ") {
					t.Fatalf("unrouted standby displaced the predecessor\n%s", commands)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			standby := strings.Index(commands, "standby >")
			removal := strings.Index(commands, "docker rm OLD1")
			if tc.stopped {
				removal = strings.Index(commands, "docker rm -f OLD1")
			}
			if standby < 0 || removal < standby || promotion < removal {
				t.Fatalf("wanted standby, removal, then activation\n%s", commands)
			}
			if tc.resume && strings.Contains(commands, " up -d ") {
				t.Fatalf("resume should adopt the existing candidate\n%s", commands)
			}
		})
	}
}

func TestRollbackToLegacyRollingStopsHandoffBeforeStarting(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		stopFails   bool
	}{
		{name: "running predecessor", state: "running"},
		{name: "already stopped predecessor", state: "exited"},
		{name: "stop failed", state: "running", stopFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := rollFake()
			base := f.Dynamic
			f.Dynamic = func(cmd string) (transport.Result, bool) {
				switch {
				case strings.Contains(cmd, "label=onebox.handoff=true"):
					return transport.Result{Stdout: "OLD1"}, true
				case strings.Contains(cmd, ".State.Status") && strings.HasSuffix(cmd, " OLD1"):
					return transport.Result{Stdout: tc.state}, true
				case tc.stopFails && strings.HasPrefix(cmd, "docker stop ") && strings.HasSuffix(cmd, " OLD1"):
					return transport.Result{ExitCode: 1, Stderr: "stop failed"}, true
				}
				return base(cmd)
			}
			cfg := testConfig()
			delete(cfg.Workloads, "worker")
			cfg.Deployment.Order = []string{"web"}
			e := New(cfg, testProject(t), f, Options{Out: io.Discard, Sleep: noSleep})
			err := e.releaseRoles(context.Background(), "/var/lib/onebox/app/releases/R1/compose.yaml")
			commands := strings.Join(f.Commands, "\n")
			start := strings.Index(commands, " up -d ")
			if tc.stopFails {
				if err == nil || start != -1 {
					t.Fatalf("legacy Rolling started after an unconfirmed stop: %v\n%s", err, commands)
				}
				return
			}
			remove := "docker rm OLD1"
			if tc.state == "exited" {
				remove = "docker rm -f OLD1"
				if strings.Contains(commands, "docker stop OLD1") {
					t.Fatalf("retry tried to stop an exited predecessor")
				}
			}
			if removal := strings.Index(commands, remove); err != nil || removal < 0 || start < removal {
				t.Fatalf("wanted removal before legacy Rolling started: %v\n%s", err, commands)
			}
		})
	}
}

func TestHandoffSecretGenerationConvergesOnlyWithAnActiveRole(t *testing.T) {
	for _, role := range []string{handoffStandby, handoffActive} {
		t.Run(role, func(t *testing.T) {
			cfg := testConfig()
			workload := cfg.Workloads["web"]
			workload.Strategy = "handoff"
			cfg.Workloads["web"] = workload
			f := &transport.Fake{Dynamic: func(cmd string) (transport.Result, bool) {
				switch {
				case strings.HasPrefix(cmd, "docker ps -q "):
					return transport.Result{Stdout: "NEW1"}, true
				case strings.Contains(cmd, "onebox.secret-generation"):
					return transport.Result{Stdout: "generation"}, true
				case strings.HasPrefix(cmd, "docker exec --user 0 NEW1 "):
					return transport.Result{Stdout: role}, true
				}
				return transport.Result{}, false
			}}
			e := New(cfg, testProject(t), f, Options{Out: io.Discard})
			converged, err := e.workloadOnSecretGeneration(t.Context(), "web", "generation")
			if err != nil || converged != (role == handoffActive) {
				t.Fatalf("generation with role %s converged = %v, err = %v", role, converged, err)
			}
		})
	}
}
