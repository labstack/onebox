package onebox

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/engine"
	"github.com/labstack/onebox/internal/ghdeploy"
	"github.com/labstack/onebox/internal/gitinfo"
)

// planSourceCommits decides which commits a release ships, for reporting to
// the configured GitHub repository. Only a project with a github block pays
// for the image inspection. Images are pinned by digest, so their labels, and
// therefore this answer, cannot change between plan and apply.
func planSourceCommits(ctx context.Context, lp *loadedProject, e *engine.Engine, pins map[string]string) map[string]string {
	if lp.resolved.GitHub == nil {
		return nil
	}
	dir := filepath.Dir(lp.configPath)
	checkout := ""
	// The checkout stands for the deployed configuration only when it is a
	// clone of the repository being reported to.
	repository := repositoryURL(lp.resolved.GitHub)
	if checkoutOf(repository, gitinfo.RemoteURLs(ctx, dir)) {
		checkout = gitinfo.Commit(ctx, dir)
	}
	return sourceCommits(repository, e.ImageSources(ctx, pins), pins, checkout)
}

// sourceCommits keys the commits a release ships by component.
//
// A workload image counts when its org.opencontainers.image.source label
// names the repository and its revision is a full commit. Each such image
// repository is one component, named by its last path element, because a
// project that deploys several images (web at one version, server at another)
// ships several commits and no single one describes it. A single image
// repository is a component too, so a project's names do not change when it
// adds a second.
//
// When no image comes from the repository, the repository holds only the
// configuration, and the clean checkout's commit is what was deployed, under
// the key "". A dirty or unknown checkout reports nothing rather than
// something untrue.
//
// An image repository whose workloads carry different revisions, or no full
// revision, has no one commit and is left out.
func sourceCommits(repository string, sources map[string]engine.ImageSource, pins map[string]string, checkout string) map[string]string {
	want := normalizeRepositoryURL(repository)
	byComponent := map[string]map[string]bool{}
	for workload := range pins {
		// An image whose provenance is unknown could be from the repository,
		// so neither the checkout fallback nor the components can be trusted.
		if source, ok := sources[workload]; !ok || source.Unknown {
			return nil
		}
	}
	for workload, source := range sources {
		if normalizeRepositoryURL(source.Source) != want {
			continue
		}
		component := imageComponent(pins[workload])
		if component == "" {
			continue
		}
		if byComponent[component] == nil {
			byComponent[component] = map[string]bool{}
		}
		// An image from the repository without a usable revision still
		// counts as a component: it rules out the checkout fallback, because
		// the checkout says nothing about what that image was built from.
		revision := ""
		if fullCommit(source.Revision) {
			revision = strings.ToLower(source.Revision)
		}
		byComponent[component][revision] = true
	}
	if len(byComponent) == 0 {
		if checkout == "" {
			return nil
		}
		return map[string]string{"": checkout}
	}
	out := map[string]string{}
	for component, revisions := range byComponent {
		if len(revisions) != 1 || revisions[""] {
			continue
		}
		for revision := range revisions {
			out[component] = revision
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeRepositoryURL reduces the URL forms a repository is written in,
// https, ssh and scp-like, to host/owner/name.
func normalizeRepositoryURL(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	s = strings.TrimPrefix(s, "git+")
	for _, scheme := range []string{"https://", "http://", "ssh://", "git://"} {
		s = strings.TrimPrefix(s, scheme)
	}
	if at := strings.Index(s, "@"); at >= 0 && at < strings.IndexAny(s+"/", ":/") {
		s = s[at+1:]
	}
	// scp-like git@github.com:owner/name
	if colon := strings.Index(s, ":"); colon >= 0 && !strings.Contains(s[:colon], "/") {
		s = s[:colon] + "/" + s[colon+1:]
	}
	return strings.TrimPrefix(s, "www.")
}

// repositoryURL is the web URL of the configured repository, on the host its
// API serves.
func repositoryURL(github *app.GitHub) string {
	return "https://" + ghdeploy.WebHost(github.APIURL) + "/" + github.Repository
}

// checkoutOf reports whether any of a checkout's remotes is the repository.
func checkoutOf(repository string, remotes []string) bool {
	want := normalizeRepositoryURL(repository)
	for _, remote := range remotes {
		if normalizeRepositoryURL(remote) == want {
			return true
		}
	}
	return false
}

// ValidSourceCommits keeps a recorded set only when every entry is one this
// package could have produced: a full commit under "" or an image repository
// name. Commits read back from a host are not trusted to be well formed.
func ValidSourceCommits(commits map[string]string) map[string]string {
	if len(commits) == 0 {
		return nil
	}
	for component, commit := range commits {
		if !fullCommit(commit) || (component != "" && !validComponent(component)) {
			return nil
		}
	}
	return commits
}

// validComponent is the OCI repository name-component alphabet.
func validComponent(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i, c := range s {
		alnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !alnum && (i == 0 || (c != '.' && c != '_' && c != '-')) {
			return false
		}
	}
	return true
}

// imageComponent is an image reference's repository basename:
// ghcr.io/labstack/monk-web:1.2@sha256:... is monk-web.
func imageComponent(ref string) string {
	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}
	name := ref
	if slash := strings.LastIndex(name, "/"); slash >= 0 {
		name = name[slash+1:]
	}
	if colon := strings.Index(name, ":"); colon >= 0 {
		name = name[:colon]
	}
	return name
}

func fullCommit(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range strings.ToLower(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

var _ = app.GitHub{}
