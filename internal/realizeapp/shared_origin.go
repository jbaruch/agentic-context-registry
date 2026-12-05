package realizeapp

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

const codeDependencySharedOrigin = "dependency_shared_origin"

// sharedOriginNotices uses canonical source IDs from materialized direct locks.
// It compares provenance, not package versions, hashes, or artifact selections.
func sharedOriginNotices(packages []adapter.Package) []adapter.Notice {
	skillsByRepo := make(map[string][]string)
	tesslSources := make(map[string]bool)
	for _, pkg := range packages {
		scheme, id, _ := strings.Cut(pkg.Source, ":")
		switch scheme {
		case "skills-sh":
			repo, _, _ := strings.Cut(id, "#")
			skillsByRepo[repo] = append(skillsByRepo[repo], pkg.Source)
		case "tessl":
			tesslSources[pkg.Source] = true
		}
	}

	var notices []adapter.Notice
	for _, pkg := range packages {
		id, github := strings.CutPrefix(pkg.Source, "github:")
		if !github {
			continue
		}
		repo, _, _ := strings.Cut(id, "#")
		for _, skill := range skillsByRepo[repo] {
			notices = append(notices, adapter.Notice{Code: codeDependencySharedOrigin, Message: fmt.Sprintf(
				"%s and %s use the same GitHub repository. Their artifact selections may differ. ACR will realize both.", pkg.Source, skill)})
		}
		if tessl := "tessl:" + pkg.Manifest.Source.TesslIdentity; tesslSources[tessl] {
			notices = append(notices, adapter.Notice{Code: codeDependencySharedOrigin, Message: fmt.Sprintf(
				"%s and %s share a Tessl identity explicitly named in the GitHub manifest. Their artifact selections may differ. ACR will realize both.", pkg.Source, tessl)})
		}
	}
	slices.SortFunc(notices, func(a, b adapter.Notice) int { return strings.Compare(a.Message, b.Message) })
	return notices
}
