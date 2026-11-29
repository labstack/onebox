package engine

import "testing"

func TestParseImageSourceReadsSingleAndIndexConfigs(t *testing.T) {
	const rev = "0123456789abcdef0123456789abcdef01234567"
	labels := `{"org.opencontainers.image.source":"https://github.com/labstack/monk","org.opencontainers.image.revision":"` + rev + `"}`
	other := `{"org.opencontainers.image.source":"https://github.com/labstack/monk","org.opencontainers.image.revision":"fedcba9876543210fedcba9876543210fedcba98"}`
	for name, tc := range map[string]struct {
		raw  string
		want *ImageSource
	}{
		"single":             {`{"config":{"Labels":` + labels + `}}`, &ImageSource{Source: "https://github.com/labstack/monk", Revision: rev}},
		"index agrees":       {`{"linux/amd64":{"config":{"Labels":` + labels + `}},"linux/arm64":{"config":{"Labels":` + labels + `}}}`, &ImageSource{Source: "https://github.com/labstack/monk", Revision: rev}},
		"index disagrees":    {`{"linux/amd64":{"config":{"Labels":` + labels + `}},"linux/arm64":{"config":{"Labels":` + other + `}}}`, nil},
		"no labels":          {`{"config":{}}`, &ImageSource{}},
		"not json":           {`ERROR: not found`, nil},
		"empty index":        {`{}`, nil},
		"platform not image": {`{"linux/amd64":"x"}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got := parseImageSource([]byte(tc.raw))
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("parseImageSource = %+v, want %+v", got, tc.want)
			}
		})
	}
}
