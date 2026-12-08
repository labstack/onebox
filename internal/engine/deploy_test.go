package engine

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/release"
	"github.com/labstack/onebox/internal/transport"
)

// happyFake scripts an entire single-host deploy: rolling web, recreate
// worker, service postgres healthy, verify green, lock/fence/journal on
// fake defaults (exit 0).
// guardedHealthcheck is what generation emits for every shell-form check: the
// drain guard first, so a rollout can take the container out of rotation before
// it stops it. A rollout probes for this, and a fake that did not answer would
// exercise the unguardable path in every test.
const guardedHealthcheck = `["CMD-SHELL","[ -f /tmp/onebox-drain ] \u0026\u0026 exit 1; curl -fsS 'http://127.0.0.1:80/'"]`

const enginePreviousFrontendProject = `apiVersion: onebox.run/v1alpha2
kind: Application
metadata:
  name: sample
spec:
  environments:
    production:
      server: deploy@h
  workloads:
    frontend:
      role: Application
      image: ghcr.io/x/app:v1
      health: {http: /healthz, port: 8080, interval: 5s, startPeriod: 5s, within: 120s}
  deployment:
    order: [frontend]
`

func seedStagedApplicationManifest(f *transport.Fake, releaseID string) {
	manifest, err := release.NewManifest(releaseID, release.KindApplication, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		panic(err)
	}
	command, input, err := release.ManifestWrite(testConfig().NamesFor("production"), manifest)
	if err != nil {
		panic(err)
	}
	if result, runErr := f.RunInput(context.Background(), command, input); runErr != nil || result.ExitCode != 0 {
		panic("seed staged application manifest")
	}
	f.Commands = nil
	f.Inputs = nil
}

func happyFake() *transport.Fake {
	f := &transport.Fake{}
	f.Dynamic = func(cmd string) (transport.Result, bool) {
		if strings.Contains(cmd, "Config.Healthcheck") {
			return transport.Result{Stdout: `{"Test":` + guardedHealthcheck + `,"Interval":5000000000,"Retries":3}` + "\n"}, true
		}
		// The host scheduled jobs need: systemd 252 or newer.
		if strings.Contains(cmd, "systemctl --version") {
			return transport.Result{Stdout: "systemd 255 (255.4-1ubuntu8)\n"}, true
		}
		// server roll state, derived from history so the loop converges: NEW1
		// appears after a scale, OLD1 disappears once removed, names track renames.
		scaled, oldGone, drained := false, false, false
		scaleCount, recreateCount := 0, 0
		initialScaleCount, initialRecreateCount := 0, 0
		seenExactReleaseQuery := false
		recoveryRelease := ""
		interruptedOldGone := false
		newGone, workerGone := false, false
		name := map[string]string{"OLD1": "web"}
		for _, c := range f.Commands {
			if recoveryRelease == "" && strings.Contains(c, "docker ps -a --filter label=onebox.app=") && strings.Contains(c, "label=onebox.release=") {
				_, releaseFilter, _ := strings.Cut(c, "label=onebox.release=")
				recoveryRelease = strings.Fields(releaseFilter)[0]
				// Recovery rolls the predecessor into NEW1/W1; the interrupted
				// web replica becomes OLD1 in this fixture's next roll.
				scaled, oldGone, drained = false, false, false
				scaleCount, recreateCount = 0, 0
				initialScaleCount, initialRecreateCount = 0, 0
				newGone, workerGone = false, true
				name = map[string]string{"OLD1": "web"}
				seenExactReleaseQuery = true
			}
			if strings.Contains(c, "docker ps -aq") && strings.Contains(c, "label=onebox.app=") && strings.Contains(c, "label=onebox.release=") {
				seenExactReleaseQuery = true
			}
			if strings.Contains(c, "--scale web=") {
				scaled = true
				scaleCount++
				if !seenExactReleaseQuery {
					initialScaleCount++
				}
			}
			if strings.Contains(c, "--force-recreate --timeout 30 worker") {
				recreateCount++
				if !seenExactReleaseQuery {
					initialRecreateCount++
				}
			}
			if strings.Contains(c, "docker rm OLD1") || strings.Contains(c, "docker rm -f OLD1") {
				oldGone = true
				if recoveryRelease != "" {
					interruptedOldGone = true
				}
			}
			if strings.Contains(c, "docker rm -f NEW1") {
				newGone = true
			}
			if strings.Contains(c, "docker rm -f W1") {
				workerGone = true
			}
			if strings.Contains(c, "onebox-drain") {
				drained = true
			}
			if i := strings.Index(c, "docker rename "); i >= 0 {
				fs := strings.Fields(c[i+len("docker rename "):])
				if len(fs) >= 2 {
					name[fs[0]] = fs[1]
				}
			}
		}
		lastField := func(s string) string {
			fs := strings.Fields(s)
			return fs[len(fs)-1]
		}
		switch {
		case strings.Contains(cmd, "label=onebox.handoff=true"):
			return transport.Result{}, true
		case strings.Contains(cmd, "docker ps -a --filter label=onebox.app=") && strings.Contains(cmd, "label=onebox.release="):
			if !interruptedOldGone {
				return transport.Result{Stdout: "OLD1|web|sample-web-1|running"}, true
			}
			return transport.Result{}, true
		// Compose counts stopped replicas toward --scale, so the roll asks for
		// them separately; these fakes model none.
		case strings.Contains(cmd, "status=exited"):
			return transport.Result{Stdout: "\n"}, true
		case strings.Contains(cmd, "State.Status"):
			return transport.Result{Stdout: "running\n"}, true
		case strings.Contains(cmd, "/_host/owner"):
			return transport.Result{Stdout: "sample production\n"}, true
		case strings.Contains(cmd, "docker network inspect --format"):
			return transport.Result{Stdout: "abc123|sample\n"}, true
		case strings.Contains(cmd, "docker version"):
			return transport.Result{Stdout: "27.0.3\n"}, true
		case strings.Contains(cmd, "imagetools inspect --help"):
			return transport.Result{Stdout: "Usage: docker buildx imagetools inspect [OPTIONS] NAME\n      --format string\n"}, true
		case strings.Contains(cmd, "docker buildx version"):
			return transport.Result{Stdout: "github.com/docker/buildx v0.33.0\n"}, true
		case strings.Contains(cmd, "compose version"):
			return transport.Result{Stdout: "2.29.1\n"}, true
		case strings.Contains(cmd, "df -Pk"):
			return transport.Result{Stdout: "4194304\n"}, true
		case strings.Contains(cmd, "service='postgres'"):
			return transport.Result{Stdout: "PG1\n"}, true
		case strings.Contains(cmd, "inspect") && strings.Contains(cmd, "PG1"):
			return transport.Result{Stdout: "healthy\n"}, true
		case strings.Contains(cmd, "compose.service='web'") && strings.Contains(cmd, "onebox.release="):
			if scaled && (!newGone || scaleCount > initialScaleCount) {
				return transport.Result{Stdout: "NEW1\n"}, true
			}
			return transport.Result{Stdout: ""}, true
		case strings.Contains(cmd, "compose.service='web'"):
			var ids []string
			if !oldGone {
				ids = append(ids, "OLD1")
			}
			if scaled && (!newGone || scaleCount > initialScaleCount) {
				ids = append(ids, "NEW1")
			}
			return transport.Result{Stdout: strings.Join(ids, "\n") + "\n"}, true
		case strings.Contains(cmd, "{{.Name}}") && (strings.Contains(cmd, "OLD1") || strings.Contains(cmd, "NEW1")):
			n := name[lastField(cmd)]
			if n == "" {
				n = "sample-web-x"
			}
			return transport.Result{Stdout: "/" + n + "\n"}, true
		case strings.Contains(cmd, "inspect") && strings.Contains(cmd, "NEW1") && strings.Contains(cmd, "Health"):
			return transport.Result{Stdout: "healthy\n"}, true
		case strings.Contains(cmd, "inspect") && strings.Contains(cmd, "OLD1") && strings.Contains(cmd, "Health"):
			if drained {
				return transport.Result{Stdout: "unhealthy\n"}, true
			}
			return transport.Result{Stdout: "healthy\n"}, true
		case strings.Contains(cmd, "{{.State.Running}}") && strings.Contains(cmd, "W1"):
			// Recreate drain observes the old worker after signalling it. The happy
			// fixture models a worker that exits promptly and can be replaced.
			return transport.Result{Stdout: "false\n"}, true
		case strings.Contains(cmd, "service='worker'") && strings.Contains(cmd, "onebox.release="):
			if !workerGone || recreateCount > initialRecreateCount {
				return transport.Result{Stdout: "W1\n"}, true
			}
			return transport.Result{}, true
		case strings.Contains(cmd, "service='worker'"):
			if !workerGone || recreateCount > initialRecreateCount {
				return transport.Result{Stdout: "W1\n"}, true
			}
			return transport.Result{}, true
		case strings.Contains(cmd, "docker ps -aq") && strings.Contains(cmd, "label=onebox.app=") && strings.Contains(cmd, "label=onebox.release="):
			if recoveryRelease != "" && strings.Contains(cmd, "label=onebox.release="+recoveryRelease) {
				if !interruptedOldGone {
					return transport.Result{Stdout: "OLD1\n"}, true
				}
				return transport.Result{}, true
			}
			var ids []string
			if initialScaleCount > 0 && !newGone {
				ids = append(ids, "NEW1")
			}
			if initialRecreateCount > 0 && !workerGone {
				ids = append(ids, "W1")
			}
			return transport.Result{Stdout: strings.Join(ids, "\n")}, true
		case strings.Contains(cmd, "{{.State.Status}}"):
			return transport.Result{Stdout: "running\n"}, true
		case strings.Contains(cmd, "IPAddress"):
			return transport.Result{Stdout: "172.20.0.5 \n"}, true
		case strings.Contains(cmd, "readlink"):
			return transport.Result{Stdout: ""}, true
		case strings.Contains(cmd, "ls -1"):
			return transport.Result{Stdout: "20260101-000000-aaa111\n"}, true
		case strings.Contains(cmd, "onebox.snapshot.yml"):
			return transport.Result{Stdout: engineProject}, true
		case strings.Contains(cmd, "/journal/"+engineTestPreviousReleaseID+".jsonl"):
			return transport.Result{Stdout: `{"deploy_id":"` + engineTestPreviousReleaseID + `","phase":"activation","event":"result","status":"ok","detail":"release=` + engineTestPreviousReleaseID + `"}` + "\n"}, true
		}
		return transport.Result{}, false
	}
	// Every test starts from the current release-store contract. Seed a serving
	// predecessor without recording setup as an operation under test.
	manifest, err := release.NewManifest(engineTestPreviousReleaseID, release.KindApplication, time.Date(2025, 12, 31, 23, 59, 0, 0, time.UTC))
	if err != nil {
		panic(err)
	}
	if err := manifest.Transition(release.StateVerified, time.Date(2025, 12, 31, 23, 59, 1, 0, time.UTC), ""); err != nil {
		panic(err)
	}
	if err := manifest.Transition(release.StateServing, time.Date(2025, 12, 31, 23, 59, 2, 0, time.UTC), ""); err != nil {
		panic(err)
	}
	command, input, err := release.ManifestWrite(testConfig().NamesFor("production"), manifest)
	if err != nil {
		panic(err)
	}
	if result, runErr := f.RunInput(context.Background(), command, input); runErr != nil || result.ExitCode != 0 {
		panic("seed serving manifest")
	}
	f.Commands = nil
	f.Inputs = nil
	return f
}

func TestDeployRefusesUnsupportedPredecessorSnapshotBeforeRuntimeMutation(t *testing.T) {
	f := happyFake()
	base := f.Dynamic
	f.Dynamic = func(command string) (transport.Result, bool) {
		switch {
		case strings.Contains(command, "readlink"):
			return transport.Result{Stdout: "releases/" + engineTestPreviousReleaseID + "\n"}, true
		case strings.Contains(command, "/"+engineTestPreviousReleaseID+"/onebox.snapshot.yml"):
			return transport.Result{Stdout: strings.Replace(enginePreviousFrontendProject, app.APIVersion, "onebox.run/v2", 1)}, true
		}
		return base(command)
	}

	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	err := e.Deploy(context.Background(), engineTestDeployReleaseID, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "snapshot unusable") || !strings.Contains(err.Error(), "schema_identity_unsupported") {
		t.Fatalf("unsupported predecessor error = %v", err)
	}
	if len(f.Uploads) != 0 {
		t.Fatalf("unsupported predecessor uploaded release files: %v", f.Uploads)
	}
	for _, command := range f.Commands {
		if strings.Contains(command, "docker restart onebox-proxy") || strings.Contains(command, "ln -sfn") {
			t.Fatalf("unsupported predecessor reached runtime mutation: %s", command)
		}
	}
}

func TestDeployRetainsPlannedWorkloadWithoutRuntimeMutation(t *testing.T) {
	f := happyFake()
	revision := "sha256:" + strings.Repeat("a", 64)
	base := f.Dynamic
	f.Dynamic = func(command string) (transport.Result, bool) {
		if strings.Contains(command, "docker ps --filter label=onebox.app=") && strings.Contains(command, "--format") {
			return transport.Result{Stdout: "OLD1|web|R0||Up (healthy)\nW1|worker|R0|" + revision + "|Up\n"}, true
		}
		return base(command)
	}
	var out bytes.Buffer
	e := New(testConfig(), testProject(t), f, Options{
		Out: &out, Sleep: noSleep,
		WorkloadPlans: map[string]WorkloadPlan{
			"worker": {
				Action: WorkloadActionRetain, Revision: revision,
				Reason: "runtime_unchanged",
			},
		},
	})
	if err := e.Deploy(context.Background(), engineTestDeployReleaseID, t.TempDir()); err != nil {
		t.Fatalf("deploy: %v\n%s", err, strings.Join(f.Commands, "\n"))
	}
	commands := strings.Join(f.Commands, "\n")
	for _, command := range f.Commands {
		if strings.Contains(command, "worker") && (strings.Contains(command, "--force-recreate") || strings.Contains(command, "docker kill") || strings.Contains(command, "docker stop")) {
			t.Fatalf("retained worker was mutated by %q:\n%s", command, commands)
		}
	}
	if !strings.Contains(commands, "--scale web=") {
		t.Fatalf("changed web workload was not released:\n%s", commands)
	}
	evidence := commands + "\n" + strings.Join(f.Inputs, "\n")
	for _, want := range []string{`"phase":"workload-plan"`, `"workload_action":"retain"`, `"role":"worker"`, `action=retain revision=sha256:`} {
		if !strings.Contains(evidence, want) {
			t.Fatalf("deployment journal is missing %q:\n%s", want, evidence)
		}
	}
}

func TestDeployUpgradesManagedProxyAfterReadOnlyPreconditions(t *testing.T) {
	f := happyFake()
	base := f.Dynamic
	proxyRuntime := legacyProxyPS(f)
	drained := false
	f.Dynamic = func(command string) (transport.Result, bool) {
		if strings.Contains(command, "docker exec OLD1 touch ") {
			drained = true
		}
		if strings.HasPrefix(command, "cat ") && strings.Contains(command, "/dynamic/onebox.yml") {
			if !drained {
				return transport.Result{Stdout: "http:\n  services:\n    previous:\n      loadBalancer:\n        servers:\n          - url: http://172.20.0.5:3000\n"}, true
			}
			return transport.Result{Stdout: "{}\n"}, true
		}
		if result, ok := proxyRuntime(command); ok {
			return result, true
		}
		return base(command)
	}
	cfg := testConfig()
	cfg.Proxy = app.Proxy{Kind: "traefik-docker", Managed: true}
	e := New(cfg, testProject(t), f, Options{Sleep: noSleep})
	if err := e.Deploy(context.Background(), engineTestDeployReleaseID, t.TempDir()); err != nil {
		t.Fatalf("deploy: %v\n%s", err, strings.Join(f.Commands, "\n"))
	}
	commands := strings.Join(f.Commands, "\n")
	proxyUpgrade := strings.Index(commands, "up -d --force-recreate discovery")
	preflight := strings.Index(commands, "docker version")
	currentRelease := strings.Index(commands, "readlink")
	if proxyUpgrade < 0 || preflight < 0 || currentRelease < 0 || preflight > proxyUpgrade || currentRelease > proxyUpgrade {
		t.Fatalf("managed proxy was not upgraded after read-only preconditions:\n%s", commands)
	}
}

func TestDeployNoOpUpgradesManagedProxyAfterReadOnlyPreflight(t *testing.T) {
	f := happyFake()
	base := f.Dynamic
	proxyRuntime := legacyProxyPS(f)
	f.Dynamic = func(command string) (transport.Result, bool) {
		if result, ok := proxyRuntime(command); ok {
			return result, true
		}
		return base(command)
	}
	cfg := testConfig()
	cfg.Proxy = app.Proxy{Kind: "traefik-docker", Managed: true}
	e := New(cfg, testProject(t), f, Options{Sleep: noSleep})
	if err := e.ValidateDeployNoOp(context.Background(), "noop-proxy-upgrade"); err != nil {
		t.Fatalf("validate no-op: %v\n%s", err, strings.Join(f.Commands, "\n"))
	}
	commands := strings.Join(f.Commands, "\n")
	proxyUpgrade := strings.Index(commands, "up -d --force-recreate discovery")
	preflight := strings.Index(commands, "docker version")
	if proxyUpgrade < 0 || preflight < 0 || preflight > proxyUpgrade {
		t.Fatalf("no-op deployment did not upgrade managed proxy after read-only preflight:\n%s", commands)
	}
}

func TestDeployPreconditionFailureDoesNotMutateManagedProxy(t *testing.T) {
	f := happyFake()
	cfg := testConfig()
	cfg.Proxy = app.Proxy{Kind: "traefik-docker", Managed: true}
	e := New(cfg, testProject(t), f, Options{
		Sleep: noSleep,
		DeployPrecondition: func(context.Context, *Engine) error {
			return errors.New("plan is stale")
		},
	})
	err := e.Deploy(context.Background(), engineTestDeployReleaseID, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "plan is stale") {
		t.Fatalf("deploy error = %v", err)
	}
	commands := strings.Join(f.Commands, "\n")
	if strings.Contains(commands, "up -d") || strings.Contains(commands, "docker restart") {
		t.Fatalf("stale plan mutated managed proxy:\n%s", commands)
	}
}

func TestDeployJournalsAndFencesLifecycle(t *testing.T) {
	f := happyFake()
	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	if err := e.Deploy(context.Background(), "20260101-000000-aaa111", t.TempDir()); err != nil {
		t.Fatalf("deploy: %v\n%s", err, strings.Join(f.Commands, "\n"))
	}
	seq := strings.Join(f.Commands, "\n")
	// journal lifecycle in order
	ordered := []string{
		`"event":"start"`,
		`"sub_step":"job:migrate","event":"result","status":"ok"`,
		`"role":"web","event":"result","status":"ok"`,
		`"role":"worker","event":"result","status":"ok"`,
		`"phase":"verify","event":"result","status":"ok"`,
		`"phase":"activation","event":"intent"`,
		`"phase":"activation","event":"result","status":"ok"`,
		`"event":"finish","status":"ok"`,
	}
	last := -1
	for _, want := range ordered {
		i := strings.Index(seq, want)
		if i < 0 {
			t.Fatalf("journal record missing %s:\n%s", want, seq)
		}
		if i < last {
			t.Fatalf("journal record out of order %s", want)
		}
		last = i
	}
	// every mutation is fence-guarded
	for _, mut := range []string{"--scale web=2", "touch /tmp/onebox-drain", "docker stop -t 30 OLD1", "--force-recreate --timeout 30 worker", "ln -sfn"} {
		for _, c := range f.Commands {
			if strings.Contains(c, mut) && !strings.Contains(c, "onebox-fenced") {
				t.Fatalf("mutation not fence-guarded: %s", c)
			}
		}
	}
	// lock released at the end
	if !strings.Contains(seq, "rm -f '/var/lib/onebox/app/lock'") {
		t.Fatal("lock never released")
	}
}

func TestDeployStopsWhenRequiredJournalEvidenceCannotBeWritten(t *testing.T) {
	for _, tt := range []struct {
		name      string
		record    string
		forbidden string
		want      string
	}{
		{name: "transfer result", record: `"phase":"transfer","event":"result","status":"ok"`, forbidden: "ONEBOX_RESULT_FILE", want: "journal transfer result"},
		{name: "release intent", record: `"phase":"release","role":"web","event":"intent"`, forbidden: "--scale web=", want: "journal release web intent"},
		{name: "release result", record: `"phase":"release","role":"web","event":"result","status":"ok"`, forbidden: "--force-recreate --timeout 30 worker", want: "journal release web result"},
		{name: "verify result", record: `"phase":"verify","event":"result","status":"ok"`, forbidden: "ln -sfn 'releases/20260101-000000-aaa111'", want: "journal verify result"},
		{name: "deploy finish", record: `"phase":"deploy","event":"finish","status":"ok"`, want: "journal deploy finish"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := happyFake()
			base := f.Dynamic
			f.Dynamic = func(cmd string) (transport.Result, bool) {
				if strings.Contains(cmd, tt.record) {
					return transport.Result{ExitCode: 74, Stderr: "journal is read-only"}, true
				}
				return base(cmd)
			}
			e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
			err := e.Deploy(context.Background(), "20260101-000000-aaa111", t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("deploy error = %v, want %q", err, tt.want)
			}
			seq := strings.Join(f.Commands, "\n")
			if tt.forbidden != "" && strings.Contains(seq, tt.forbidden) {
				t.Fatalf("deploy continued after %s journal failure:\n%s", tt.name, seq)
			}
			if tt.name == "deploy finish" && !strings.Contains(seq, "ln -sfn 'releases/20260101-000000-aaa111'") {
				t.Fatalf("finish failure must report the already-completed activation:\n%s", seq)
			}
		})
	}
}

func TestDeployEmitsVerificationAndActivationProgress(t *testing.T) {
	f := happyFake()
	var transitions []string
	e := New(testConfig(), testProject(t), f, Options{
		Out: &bytes.Buffer{}, Sleep: noSleep,
		Progress: func(phase, status, message string) {
			transitions = append(transitions, phase+":"+status+":"+message)
		},
	})
	if err := e.Deploy(context.Background(), "20260101-000000-aaa111", t.TempDir()); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	want := []string{
		"release:started:",
		"verification:started:",
		"verification:succeeded:",
		"activation:started:",
		"activation:succeeded:",
		"cleanup:started:",
		"cleanup:succeeded:",
	}
	if strings.Join(transitions, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transitions = %#v, want %#v", transitions, want)
	}
}

func TestDeployPhaseOrder(t *testing.T) {
	f := happyFake()
	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	if err := e.Deploy(context.Background(), "20260101-000000-aaa111", t.TempDir()); err != nil {
		t.Fatalf("deploy: %v\ncommands:\n%s", err, strings.Join(f.Commands, "\n"))
	}
	seq := strings.Join(f.Commands, "\n")
	phases := []string{
		"docker version",                                  // preflight
		"run --rm --no-deps",                              // pre-release: the migrate job
		"--scale web=2 web",                               // release: web rolls first (order)
		"--force-recreate --timeout 30 worker",            // then worker recreates
		"curl -fsS -m 5 'http://172.20.0.5:7500/healthz'", // verify
		"ln -sfn 'releases/20260101-000000-aaa111'",       // finalize: activate
	}
	last := -1
	for _, p := range phases {
		i := strings.Index(seq, p)
		if i < 0 {
			t.Fatalf("phase step missing %q:\n%s", p, seq)
		}
		if i < last {
			t.Fatalf("phase %q out of order:\n%s", p, seq)
		}
		last = i
	}
	if len(f.Uploads) != 1 || !strings.Contains(f.Uploads[0], "/var/lib/onebox/app/releases/20260101-000000-aaa111") {
		t.Fatalf("transfer missing: %v", f.Uploads)
	}
}

func TestDeployRejectsUnsupportedSnapshotIdentity(t *testing.T) {
	f := happyFake()
	base := f.Dynamic
	readPrevious := false
	f.Dynamic = func(command string) (transport.Result, bool) {
		if strings.Contains(command, "readlink") {
			return transport.Result{Stdout: "releases/" + engineTestPreviousReleaseID + "\n"}, true
		}
		result, handled := base(command)
		if strings.Contains(command, "/onebox.snapshot.yml") && handled {
			readPrevious = true
			result.Stdout = strings.Replace(result.Stdout, app.APIVersion, "onebox.run/v1alpha1", 1)
		}
		return result, handled
	}
	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	if err := e.Deploy(t.Context(), engineTestDeployReleaseID, t.TempDir()); err == nil || !strings.Contains(err.Error(), "schema_identity_unsupported") {
		t.Fatalf("unsupported snapshot identity was not rejected: %v", err)
	}
	if !readPrevious || len(f.Uploads) != 0 {
		t.Fatal("unsupported snapshot must refuse before staging a new release")
	}
}

func TestDeployRefusesPreviousSnapshotWithRetiredExecution(t *testing.T) {
	f := happyFake()
	base := f.Dynamic
	f.Dynamic = func(command string) (transport.Result, bool) {
		if strings.Contains(command, "readlink") {
			return transport.Result{Stdout: "releases/" + engineTestPreviousReleaseID + "\n"}, true
		}
		if strings.Contains(command, "/onebox.snapshot.yml") {
			snapshot := strings.Replace(engineProject, "    migrate:\n", "    migrate:\n      execution: {}\n", 1)
			return transport.Result{Stdout: snapshot}, true
		}
		return base(command)
	}
	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	err := e.Deploy(t.Context(), engineTestDeployReleaseID, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "execution") || len(f.Uploads) != 0 {
		t.Fatalf("retired snapshot must refuse before staging: %v", err)
	}
	for _, command := range f.Commands {
		if strings.Contains(command, "run --rm --no-deps") || strings.Contains(command, "--scale web=") {
			t.Fatalf("retired workflow snapshot reached runtime mutation: %s", command)
		}
	}
}

func TestDeployRetiresWorkloadRemovedByRenameAfterActivation(t *testing.T) {
	f := happyFake()
	base := f.Dynamic
	f.Dynamic = func(cmd string) (transport.Result, bool) {
		draining := false
		removed := false
		for _, previous := range f.Commands {
			draining = draining || strings.Contains(previous, "docker exec FRONT1 touch /tmp/onebox-drain")
			removed = removed || strings.Contains(previous, "docker rm FRONT1")
		}
		switch {
		case strings.Contains(cmd, "readlink"):
			return transport.Result{Stdout: "releases/" + engineTestPreviousReleaseID + "\n"}, true
		case strings.Contains(cmd, "/"+engineTestPreviousReleaseID+"/onebox.snapshot.yml"):
			return transport.Result{Stdout: enginePreviousFrontendProject}, true
		case strings.Contains(cmd, "docker ps -q") && strings.Contains(cmd, "service='frontend'"):
			if removed {
				return transport.Result{}, true
			}
			return transport.Result{Stdout: "FRONT1\n"}, true
		case strings.Contains(cmd, "inspect") && strings.Contains(cmd, "FRONT1") && strings.Contains(cmd, "State.Health"):
			if draining {
				return transport.Result{Stdout: "unhealthy\n"}, true
			}
			return transport.Result{Stdout: "healthy\n"}, true
		}
		return base(cmd)
	}

	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	if err := e.Deploy(context.Background(), engineTestDeployReleaseID, t.TempDir()); err != nil {
		t.Fatalf("deploy renamed workload: %v\ncommands:\n%s", err, strings.Join(f.Commands, "\n"))
	}
	seq := strings.Join(f.Commands, "\n")
	verifyAt := strings.Index(seq, "curl -fsS -m 5")
	activateAt := strings.Index(seq, "ln -sfn 'releases/"+engineTestDeployReleaseID+"'")
	drainAt := strings.Index(seq, "docker exec FRONT1 touch /tmp/onebox-drain")
	removeAt := strings.Index(seq, "docker rm FRONT1")
	if verifyAt < 0 || activateAt < verifyAt || drainAt < activateAt || removeAt < drainAt {
		t.Fatalf("old workload must drain only after verify and activation:\n%s", seq)
	}
	if strings.Contains(seq, "--remove-orphans") {
		t.Fatalf("rename cleanup must not use broad Compose orphan removal:\n%s", seq)
	}
	if strings.Contains(seq, "docker volume rm") {
		t.Fatalf("retiring a workload must preserve its volumes:\n%s", seq)
	}
}

func TestVerifyFailureBlocksActivation(t *testing.T) {
	f := happyFake()
	base := f.Dynamic
	f.Dynamic = func(cmd string) (transport.Result, bool) {
		if strings.Contains(cmd, "curl -fsS") {
			return transport.Result{ExitCode: 22, Stderr: "404"}, true
		}
		return base(cmd)
	}
	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	if err := e.Deploy(context.Background(), "20260101-000000-aaa111", t.TempDir()); err == nil {
		t.Fatal("verify failure must fail the deploy")
	}
	if strings.Contains(strings.Join(f.Commands, "\n"), "ln -sfn") {
		t.Fatal("failed verify must not activate the release")
	}
}

func TestRollbackReplaysPreviousRelease(t *testing.T) {
	f := happyFake()
	seedRollbackState(t, f)
	base := f.Dynamic
	f.Dynamic = func(cmd string) (transport.Result, bool) {
		if strings.Contains(cmd, "readlink") {
			return transport.Result{Stdout: "releases/20260102-000000-bbb222\n"}, true
		}
		if strings.Contains(cmd, "ls -1") {
			return transport.Result{Stdout: "20260101-000000-aaa111\n20260102-000000-bbb222\n"}, true
		}
		return base(cmd)
	}
	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	if err := e.Rollback(context.Background()); err != nil {
		t.Fatalf("rollback: %v\n%s", err, strings.Join(f.Commands, "\n"))
	}
	seq := strings.Join(f.Commands, "\n")
	if !strings.Contains(seq, "releases/20260101-000000-aaa111/compose.yaml") {
		t.Fatalf("rollback must target previous release dir:\n%s", seq)
	}
	if !strings.Contains(seq, "ln -sfn 'releases/20260101-000000-aaa111'") {
		t.Fatalf("rollback must re-activate previous:\n%s", seq)
	}
}

// A deploy rolls workloads and runs its own gate jobs. An orphaned job
// container still changing data underneath it is the overlap the lock exists to
// prevent, and the lock does not catch it once its holder is gone.
func TestDeployRefusesWhileAForeignJobContainerRuns(t *testing.T) {
	f := happyFake()
	inner := f.Dynamic
	f.Dynamic = func(cmd string) (transport.Result, bool) {
		if strings.Contains(cmd, "label='onebox.operation'") {
			return transport.Result{Stdout: "abc123def456 other-op 2\n"}, true
		}
		return inner(cmd)
	}
	e := New(testConfig(), testProject(t), f, Options{Out: &bytes.Buffer{}, Sleep: noSleep})
	err := e.Deploy(context.Background(), "20260101-000000-aaa111", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "other-op") {
		t.Fatalf("deploy = %v, want a refusal naming the foreign operation", err)
	}
	// Refused before anything is rolled or any gate job runs.
	if seq := strings.Join(f.Commands, "\n"); strings.Contains(seq, "--scale web=") {
		t.Fatalf("the deploy rolled anyway:\n%s", seq)
	}
}

// A refused deploy keeps the application lock, and has to say so: an operator
// who is told only that the deploy stopped will not know the host is still held.
func TestDeployKeepsAndExplainsTheLockWhenItRefuses(t *testing.T) {
	f := happyFake()
	inner := f.Dynamic
	f.Dynamic = func(cmd string) (transport.Result, bool) {
		if strings.Contains(cmd, "label='onebox.operation'") {
			return transport.Result{Stdout: "abc123def456 other-op 2\n"}, true
		}
		return inner(cmd)
	}
	var out bytes.Buffer
	e := New(testConfig(), testProject(t), f, Options{Out: &out, Sleep: noSleep})
	if err := e.Deploy(context.Background(), "20260101-000000-aaa111", t.TempDir()); err == nil {
		t.Fatal("expected a refusal")
	}
	for _, c := range f.Commands {
		if strings.Contains(c, "rm -f '/var/lib/onebox/app/lock'") {
			t.Fatalf("the lock was released over a live container:\n%s", c)
		}
	}
	if s := out.String(); !strings.Contains(s, "lock is being kept") {
		t.Fatalf("the operator was not told the lock is held:\n%s", s)
	}
}
