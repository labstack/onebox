package e2e

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/engine"
	"github.com/labstack/onebox/internal/transport"
)

func TestHandoffRoleSurvivesRestart(t *testing.T) {
	gate(t)
	ctx := t.Context()
	dir := t.TempDir()
	name := fmt.Sprintf("obhandoff%d", time.Now().UnixNano())
	network := name + "-ingress"
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	config := fmt.Sprintf(`apiVersion: onebox.run/v1alpha2
kind: Application
metadata:
  name: %s
spec:
  environments:
    production: {server: local}
  proxy: {managed: true, network: %s}
  workloads:
    web:
      image: busybox:1.37
      command: [sleep, "86400"]
      strategy: Handoff
      routes:
        - {hostname: handoff.example.com, port: 8080}
      health: {exec: "true", interval: 1s, retries: 1, within: 15s}
      drain: {grace: 1s}
`, name, network)
	configPath := filepath.Join(dir, "ob.yml")
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	spec, err := app.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := spec.Resolve("production")
	if err != nil {
		t.Fatal(err)
	}
	stage := func(id string) string {
		t.Helper()
		rendered, err := resolved.Render("production", id, nil)
		if err != nil {
			t.Fatal(err)
		}
		releaseDir := filepath.Join(dir, id)
		if err := os.Mkdir(releaseDir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(releaseDir, "compose.yaml")
		if err := os.WriteFile(path, rendered.Bytes, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	first, second := stage("first"), stage("second")
	workload := resolved.Workloads["web"]
	legacy := workload
	legacy.Strategy = "recreate"
	resolved.Workloads["web"] = legacy
	legacyCompose := stage("legacy")
	resolved.Workloads["web"] = workload
	docker("network", "create", network)
	t.Cleanup(func() {
		cleanup, cancel := testCleanupContext()
		defer cancel()
		exec.CommandContext(cleanup, "docker", "compose", "-p", name, "-f", second, "down", "-v", "--remove-orphans").Run()
		exec.CommandContext(cleanup, "docker", "network", "rm", network, resolved.NamesFor("production").ApplicationNetwork()).Run()
	})
	docker("network", "create", resolved.NamesFor("production").ApplicationNetwork())

	// Exercise the real Docker protocol without starting a host-scoped proxy
	// on the test machine. Routing order is covered by the engine tests.
	resolved.Proxy.Managed = false
	e := engine.New(resolved, nil, transport.NewLocal(), engine.Options{Out: io.Discard, Environment: "production"})
	if err := e.RollRole(ctx, "web", first); err != nil {
		t.Fatal(err)
	}
	holder := name + "-web-1"
	roleOf := func(id string) string {
		return docker("exec", id, "sh", "-c", "if [ -f /run/onebox/role ]; then cat /run/onebox/role; else printenv ONEBOX_ROLE; fi")
	}
	if role := roleOf(holder); role != "active" {
		t.Fatalf("first container role = %q", role)
	}

	docker("compose", "-p", name, "-f", second, "up", "-d", "--no-deps", "--no-recreate", "--scale", "web=2", "web")
	standby := docker("ps", "-q", "--filter", "label=com.docker.compose.project="+name, "--filter", "label=onebox.release=second")
	if role := roleOf(standby); role != "standby" {
		t.Fatalf("replacement role during overlap = %q", role)
	}
	if role := roleOf(holder); role != "active" {
		t.Fatalf("predecessor role during overlap = %q", role)
	}
	if err := e.RollRole(ctx, "web", second); err != nil {
		t.Fatal(err)
	}
	if id := docker("inspect", "-f", "{{.Id}}", holder); !strings.HasPrefix(id, standby) {
		t.Fatalf("roll did not adopt the existing standby %s: got %s", standby, id)
	}
	docker("restart", "-t", "1", holder)
	if role := docker("exec", "--user", "65534", holder, "cat", app.HandoffRoleFile); role != "active" {
		t.Fatalf("replacement role after restart for a non-root reader = %q", role)
	}

	roleVolume := docker("inspect", "-f", `{{range .Mounts}}{{if eq .Destination "/run/onebox"}}{{.Name}}{{end}}{{end}}`, holder)
	if roleVolume == "" {
		t.Fatal("running holder has no role volume")
	}
	resolved.Workloads["web"] = legacy
	if err := e.RecreateRole(ctx, "web", legacyCompose); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "docker", "volume", "inspect", roleVolume).CombinedOutput(); err == nil || !strings.Contains(string(out), "no such volume") {
		t.Fatalf("leaving Handoff did not remove role volume %s: %v\n%s", roleVolume, err, out)
	}
}
