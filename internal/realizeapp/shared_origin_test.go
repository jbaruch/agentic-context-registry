package realizeapp

import (
	"slices"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestSharedOriginNotices(t *testing.T) {
	const (
		github = "github:acme/demo#plugin"
		tessl  = "tessl:legacy/demo"
		skillA = "skills-sh:acme/demo#alpha"
		skillB = "skills-sh:acme/demo#beta"
	)
	packageWithIdentity := func(source, identity string) adapter.Package {
		return adapter.Package{Source: source, Manifest: manifest.Manifest{
			Name: "legacy/demo", Source: manifest.Source{TesslIdentity: identity},
		}}
	}
	for _, test := range []struct {
		name     string
		packages []adapter.Package
		want     []string
	}{
		{
			name: "cross-scheme matches in source order despite reversed inputs",
			packages: []adapter.Package{
				{Source: skillB}, {Source: tessl}, packageWithIdentity(github, "legacy/demo"), {Source: skillA},
			},
			want: []string{
				github + " and " + skillA + " use the same GitHub repository. Their artifact selections may differ. ACR will realize both.",
				github + " and " + skillB + " use the same GitHub repository. Their artifact selections may differ. ACR will realize both.",
				github + " and " + tessl + " share a Tessl identity explicitly named in the GitHub manifest. Their artifact selections may differ. ACR will realize both.",
			},
		},
		{
			name: "different repo and different Tessl identity",
			packages: []adapter.Package{
				{Source: "skills-sh:other/demo#alpha"}, {Source: tessl}, packageWithIdentity(github, "other/demo"),
			},
		},
		{
			name: "no inference from matching name or other schemes",
			packages: []adapter.Package{
				{Source: tessl}, packageWithIdentity(github, ""), packageWithIdentity("vendor:legacy/demo", "legacy/demo"),
				{Source: "npm:acme/demo"},
			},
		},
		{
			name: "only same-scheme pairs",
			packages: []adapter.Package{
				{Source: skillA}, {Source: skillB},
				packageWithIdentity("github:other/demo#alpha", "legacy/demo"),
				packageWithIdentity("github:other/demo#beta", "legacy/demo"),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var messages []string
			for _, notice := range sharedOriginNotices(test.packages) {
				if notice.Code != "dependency_shared_origin" {
					t.Errorf("unexpected notice code %q", notice.Code)
				}
				messages = append(messages, notice.Message)
			}
			if !slices.Equal(messages, test.want) {
				t.Fatalf("shared-origin messages = %q, want %q", messages, test.want)
			}
		})
	}
}
