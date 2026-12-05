package packageref

import "regexp"

// GitHubRepositoryPattern matches the owner and repository of a canonical GitHub source.
const GitHubRepositoryPattern = `([a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?)/([a-z0-9](?:[a-z0-9._-]*[a-z0-9])?)`

// GitHubPluginSlugPattern matches the selector after # in a GitHub source.
const GitHubPluginSlugPattern = `[a-z][a-z0-9]*(?:-[a-z0-9]+)*`

// SkillsSHSourcePattern selects one skill within a canonical GitHub repository.
const SkillsSHSourcePattern = `skills-sh:([a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?)/([a-z0-9](?:[a-z0-9._-]*[a-z0-9])?)#([a-z][a-z0-9]*(?:-[a-z0-9]+)*)`

var SkillsSHSource = regexp.MustCompile("^" + SkillsSHSourcePattern + "$")
var FullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// NPMSourcePattern matches the supported scoped npm identity without anchors.
// The components cannot contain the "__" delimiter used in native paths.
const NPMSourcePattern = `npm:[a-z0-9]+(?:[._-][a-z0-9]+)*/[a-z0-9]+(?:[._-][a-z0-9]+)*`

// MaxNPMSourceBytes accounts for the source prefix and npm's 214-byte
// limit on the published name, including the leading @.
const MaxNPMSourceBytes = len("npm:") + 213

// TesslSourcePattern matches a public Tessl workspace and package.
const TesslSourcePattern = `tessl:[a-z0-9]+(?:-[a-z0-9]+)*/[a-z0-9]+(?:-[a-z0-9]+)*`

var TesslSource = regexp.MustCompile("^" + TesslSourcePattern + "$")

// TesslVersionPattern matches exact Tessl SemVer publications, including
// prereleases and build metadata but not tags or ranges.
const TesslVersionPattern = `(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?`

var TesslVersion = regexp.MustCompile("^" + TesslVersionPattern + "$")
