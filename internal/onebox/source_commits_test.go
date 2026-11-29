package onebox

import (
	"reflect"
	"testing"

	"github.com/labstack/onebox/internal/app"
	"github.com/labstack/onebox/internal/engine"
)

func img(source, revision string) engine.ImageSource {
	return engine.ImageSource{Source: source, Revision: revision}
}

func TestSourceCommitsPrefersImagesFromTheRepository(t *testing.T) {
	const (
		a        = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		b        = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		checkout = "cccccccccccccccccccccccccccccccccccccccc"
		repo     = "https://github.com/labstack/monk"
		src      = "https://github.com/labstack/monk"
		docker   = "https://github.com/docker-library/docker"
	)
	monk := map[string]string{
		"web":     "ghcr.io/labstack/monk-web:1@sha256:1",
		"server":  "ghcr.io/labstack/monk-server:2@sha256:2",
		"migrate": "ghcr.io/labstack/monk-server:2@sha256:2",
		"tool":    "docker:29-cli@sha256:3",
	}
	single := map[string]string{
		"server":  "ghcr.io/labstack/monk-server:2@sha256:2",
		"migrate": "ghcr.io/labstack/monk-server:2@sha256:2",
		"tool":    "docker:29-cli@sha256:3",
	}
	for name, tc := range map[string]struct {
		pins     map[string]string
		sources  map[string]engine.ImageSource
		checkout string
		want     map[string]string
	}{
		"one image repository is still a component": {
			pins:     single,
			sources:  map[string]engine.ImageSource{"server": img(src, a), "migrate": img(src, a), "tool": img(docker, b)},
			checkout: checkout,
			want:     map[string]string{"monk-server": a},
		},
		"several image repositories are components": {
			pins:    monk,
			sources: map[string]engine.ImageSource{"web": img(src+".git", b), "server": img("HTTPS://github.com/LabStack/monk/", a), "migrate": img(src, a), "tool": img(docker, b)},
			want:    map[string]string{"monk-web": b, "monk-server": a},
		},
		"an image repository at two commits is left out": {
			pins:    monk,
			sources: map[string]engine.ImageSource{"web": img(src, b), "server": img(src, a), "migrate": img(src, b), "tool": img("", "")},
			want:    map[string]string{"monk-web": b},
		},
		"no image from the repository falls back to the checkout": {
			pins:     map[string]string{"tool": "docker:29-cli@sha256:3"},
			sources:  map[string]engine.ImageSource{"tool": img(docker, b)},
			checkout: checkout,
			want:     map[string]string{"": checkout},
		},
		"an image from the repository without a full revision rules out the checkout": {
			pins:     single,
			sources:  map[string]engine.ImageSource{"server": img(src, "abc1234"), "migrate": img(src, "abc1234"), "tool": img(docker, b)},
			checkout: checkout,
			want:     nil,
		},
		"an image that could not be read reports nothing": {
			pins:     single,
			sources:  map[string]engine.ImageSource{"server": img(src, a), "migrate": img(src, a), "tool": {Unknown: true}},
			checkout: checkout,
			want:     nil,
		},
		"a workload missing from the sources reports nothing": {
			pins:     monk,
			sources:  map[string]engine.ImageSource{"server": img(src, a), "migrate": img(src, a), "tool": img(docker, b)},
			checkout: checkout,
			want:     nil,
		},
		"no checkout and no image reports nothing": {
			pins:    map[string]string{"tool": "docker:29-cli@sha256:3"},
			sources: map[string]engine.ImageSource{"tool": img(docker, b)},
			want:    nil,
		},
		"the only repository disagreeing with itself reports nothing": {
			pins:     map[string]string{"server": "ghcr.io/labstack/monk-server:2@sha256:2", "migrate": "ghcr.io/labstack/monk-server:3@sha256:4"},
			sources:  map[string]engine.ImageSource{"server": img(src, a), "migrate": img(src, b)},
			checkout: checkout,
			want:     nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := sourceCommits(repo, tc.sources, tc.pins, tc.checkout); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("sourceCommits = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckoutOfMatchesEveryRemoteForm(t *testing.T) {
	for _, remote := range []string{
		"https://github.com/labstack/shop.git",
		"git@github.com:labstack/shop.git",
		"ssh://git@github.com/LabStack/shop",
		"https://github.com/labstack/shop/",
	} {
		if !checkoutOf("https://github.com/labstack/shop", []string{"https://github.com/acme/fork.git", remote}) {
			t.Fatalf("%s is labstack/shop", remote)
		}
	}
	for _, remotes := range [][]string{nil, {"git@github.com:acme/infra.git"}, {"https://gitlab.com/labstack/shop.git"}} {
		if checkoutOf("https://github.com/labstack/shop", remotes) {
			t.Fatalf("%v is not labstack/shop", remotes)
		}
	}
}

func TestValidSourceCommitsRefusesAnythingMalformed(t *testing.T) {
	const c = "0123456789abcdef0123456789abcdef01234567"
	for _, ok := range []map[string]string{{"": c}, {"monk-web": c, "monk-server": c}} {
		if ValidSourceCommits(ok) == nil {
			t.Fatalf("%v is valid", ok)
		}
	}
	for _, bad := range []map[string]string{nil, {"": "main"}, {"": c[:12]}, {"Web Server": c}, {"-x": c}, {"monk-web": c, "": "HEAD"}} {
		if ValidSourceCommits(bad) != nil {
			t.Fatalf("%v must be refused", bad)
		}
	}
}

func TestRepositoryURLFollowsTheAPIHost(t *testing.T) {
	for apiURL, want := range map[string]string{
		"":                                  "https://github.com/acme/shop",
		"https://api.github.com":            "https://github.com/acme/shop",
		"https://api.acme.ghe.com":          "https://acme.ghe.com/acme/shop",
		"https://github.example.com/api/v3": "https://github.example.com/acme/shop",
		"https://api.corp.example/api/v3":   "https://api.corp.example/acme/shop",
	} {
		if got := repositoryURL(&app.GitHub{Repository: "acme/shop", APIURL: apiURL}); got != want {
			t.Fatalf("repositoryURL(%q) = %q, want %q", apiURL, got, want)
		}
	}
	if !checkoutOf(repositoryURL(&app.GitHub{Repository: "acme/shop", APIURL: "https://github.example.com/api/v3"}), []string{"git@github.example.com:acme/shop.git"}) {
		t.Fatal("an Enterprise Server remote is a checkout of its repository")
	}
}
