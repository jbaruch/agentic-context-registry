package packageref

// NPMSourcePattern matches the supported scoped npm identity without anchors.
// The components cannot contain the "__" delimiter used in native paths.
const NPMSourcePattern = `npm:[a-z0-9]+(?:[._-][a-z0-9]+)*/[a-z0-9]+(?:[._-][a-z0-9]+)*`

// MaxNPMSourceBytes accounts for the source prefix and npm's 214-byte
// limit on the published name, including the leading @.
const MaxNPMSourceBytes = len("npm:") + 213
