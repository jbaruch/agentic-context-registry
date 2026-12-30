package realizeapp

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// receiptVersions names each locked package and its version, in lock order.
func receiptVersions(locks []dependency.LockedDependency) map[string]string {
	versions := make(map[string]string, len(locks))
	for _, locked := range locks {
		versions[locked.Source] = locked.Installed()
	}
	return versions
}

// receiptPath reports a skill as its directory so a receipt names where the
// skill went, not each file in it.
func receiptPath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if part == "skills" && i+2 < len(parts) {
			return strings.Join(parts[:i+2], "/") + "/"
		}
	}
	return path
}

// receiptList sorts destinations and names a directory with three or more of
// them by its item count, so a package with many rules stays readable.
func receiptList(destinations []string) string {
	byDirectory := map[string][]string{}
	for _, destination := range destinations {
		directory := path.Dir(strings.TrimSuffix(destination, "/"))
		byDirectory[directory] = append(byDirectory[directory], destination)
	}
	var listed []string
	for directory, members := range byDirectory {
		if len(members) < 3 || directory == "." {
			listed = append(listed, members...)
			continue
		}
		listed = append(listed, fmt.Sprintf("%s/ (%d items)", directory, len(members)))
	}
	slices.Sort(listed)
	return strings.Join(listed, ", ")
}

// receiptLines name each package, its version and the native files its content
// went to, from the plan's ledger. A file several packages share is named once.
func receiptLines(result Result) []string {
	owners := map[string][]string{}
	for _, target := range result.Plan.NextLedger.Targets {
		destination := receiptPath(target.Path)
		for _, entry := range target.Entries {
			if _, locked := result.versions[entry.Source]; locked && !slices.Contains(owners[destination], entry.Source) {
				owners[destination] = append(owners[destination], entry.Source)
			}
		}
	}
	own := map[string][]string{}
	var shared []string
	for destination, sources := range owners {
		if len(sources) > 1 {
			slices.Sort(sources)
			shared = append(shared, diagnostic.Escape("Shared by "+strings.Join(sources, ", ")+": "+destination))
			continue
		}
		own[sources[0]] = append(own[sources[0]], diagnostic.Escape(destination))
	}
	packages := make([]string, 0, len(result.versions))
	for source := range result.versions {
		packages = append(packages, source)
	}
	slices.Sort(packages)
	var lines []string
	for _, source := range packages {
		value := receiptList(own[source])
		if value == "" {
			value = "no native files of its own"
		}
		lines = append(lines, diagnostic.Escape(source)+" "+result.versions[source]+" -> "+value)
	}
	slices.Sort(shared)
	return append(lines, shared...)
}
