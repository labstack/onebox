package engine

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/labstack/onebox/internal/journal"
)

// The OCI annotation keys a build stamps on an image to say where it came
// from. docker/metadata-action computes both; they reach the image when its
// labels output is passed to the build. Manifest annotations are not read.
const (
	labelImageSource   = "org.opencontainers.image.source"
	labelImageRevision = "org.opencontainers.image.revision"
)

// ImageSource is an image's declared provenance: the repository URL and the
// commit it was built from. Either is empty when the image does not say.
// Unknown marks an image whose labels could not be read at all, which is not
// the same as an image that declares nothing.
type ImageSource struct {
	Source   string
	Revision string
	Unknown  bool
}

// ImageSources reads the provenance labels of pinned workload images, keyed by
// workload. Every pinned workload is present. An image that cannot be
// inspected, or whose platforms disagree about where they came from, is
// Unknown. It never fails: provenance never decides whether a release ships.
func (e *Engine) ImageSources(ctx context.Context, pins map[string]string) map[string]ImageSource {
	out := map[string]ImageSource{}
	byRef := map[string]*ImageSource{}
	workloads := make([]string, 0, len(pins))
	for workload := range pins {
		workloads = append(workloads, workload)
	}
	sort.Strings(workloads)
	for _, workload := range workloads {
		ref := pins[workload]
		source, seen := byRef[ref]
		if !seen {
			source = e.inspectImageSource(ctx, ref)
			byRef[ref] = source
		}
		if source != nil {
			out[workload] = *source
		} else {
			out[workload] = ImageSource{Unknown: true}
		}
	}
	return out
}

func (e *Engine) inspectImageSource(ctx context.Context, ref string) *ImageSource {
	res, err := e.T.Run(ctx, "docker buildx imagetools inspect "+q(ref)+" --format '{{json .Image}}'")
	if err != nil || res.ExitCode != 0 {
		return nil
	}
	return parseImageSource([]byte(res.Stdout))
}

type imageConfig struct {
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"config"`
}

// parseImageSource accepts both shapes imagetools prints for .Image: one
// image config, or a map of platform to config for an index. An index counts
// only when every platform declares the same provenance.
func parseImageSource(raw []byte) *ImageSource {
	var probe map[string]json.RawMessage
	if json.Unmarshal(raw, &probe) != nil {
		return nil
	}
	var configs []imageConfig
	if _, single := probe["config"]; single {
		var c imageConfig
		if json.Unmarshal(raw, &c) != nil {
			return nil
		}
		configs = append(configs, c)
	} else {
		for _, platform := range probe {
			var c imageConfig
			if json.Unmarshal(platform, &c) != nil {
				return nil
			}
			configs = append(configs, c)
		}
	}
	if len(configs) == 0 {
		return nil
	}
	var found *ImageSource
	for _, c := range configs {
		s := ImageSource{
			Source:   strings.TrimSpace(c.Config.Labels[labelImageSource]),
			Revision: strings.TrimSpace(c.Config.Labels[labelImageRevision]),
		}
		if found == nil {
			found = &s
		} else if *found != s {
			return nil
		}
	}
	return found
}

// ReleaseSourceCommits returns the source commits a release's own deploy
// recorded, or nil for a release deployed before they were recorded or
// without a github block.
func (e *Engine) ReleaseSourceCommits(ctx context.Context, releaseID string) (map[string]string, error) {
	records, err := journal.Read(ctx, e.T, journal.Dir(e.names()), releaseID)
	if err != nil {
		return nil, err
	}
	return journal.Summarize(records).SourceCommits, nil
}
