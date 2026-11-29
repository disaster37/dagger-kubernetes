package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEngineOrgPodRegex(t *testing.T) {
	cases := []struct {
		name    string
		org     string
		version string
		want    string
	}{
		{
			name:    "per-org name",
			org:     "default",
			version: "v0.21.8",
			want:    `dagger-engine-default-v0-21-8`,
		},
		{
			name:    "org with dots and build separators slugged",
			org:     "my.org",
			version: "v1.0.0-beta.28",
			want:    `dagger-engine-my-org-v1-0-0-beta-28`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EngineOrgPodRegex(tc.org, tc.version); got != tc.want {
				t.Fatalf("EngineOrgPodRegex(%q,%q) = %q, want %q", tc.org, tc.version, got, tc.want)
			}
		})
	}
}

// TestEngineOrgPodRegexEscapesMeta verifies a hostile org slug cannot inject
// regex metacharacters through the pod matcher.
func TestEngineOrgPodRegexEscapesMeta(t *testing.T) {
	got := EngineOrgPodRegex(`a(b)`, "v0.21.8")
	if !strings.Contains(got, `\(`) || !strings.Contains(got, `\)`) {
		t.Fatalf("EngineOrgPodRegex did not escape metacharacters in %q", got)
	}
}

// TestFleetInfoOrgDisplayNameJSON locks the presentation field the fleet page
// uses to render a human-readable org name instead of the org-<hex> id.
func TestFleetInfoOrgDisplayNameJSON(t *testing.T) {
	raw, err := json.Marshal(FleetInfo{Version: "v0.21.8", Org: "org-1", OrgSlug: "default", OrgDisplayName: "Default Team"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"org_slug":"default"`, `"org_display_name":"Default Team"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("marshalled fleet info %s missing %s", raw, want)
		}
	}
	raw, err = json.Marshal(FleetInfo{Version: "v0.21.8"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "org_display_name") {
		t.Fatalf("empty org_display_name must be omitted: %s", raw)
	}
}
