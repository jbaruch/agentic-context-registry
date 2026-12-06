package producerconvert

import (
	"path"
	"regexp"
	"strings"
	"unicode"
)

const (
	legacyStateDir    = ".tessl"
	legacyMetadataDir = ".tessl-plugin"
	legacyStoreDir    = "plugins"
	legacyMount       = legacyStateDir + "/" + legacyStoreDir
)

var uriScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

// Recognition is broader than rewrite eligibility. In a decoded operand,
// both slash forms delimit components, empty and dot components are skipped,
// and spaces are literal (even next to a separator). Check for the mount
// both as written and as exposed by lexical parent steps. None of this
// normalization grants permission to rewrite the original operand.
func namesLegacyMount(value string) bool {
	if !legacyPathOperand(value) {
		return false
	}
	var components []string
	for part := range strings.FieldsFuncSeq(value, legacyPathSeparator) {
		switch part {
		case ".":
			continue
		case "..":
			if len(components) != 0 {
				components = components[:len(components)-1]
			}
			continue
		}
		if strings.EqualFold(part, legacyStoreDir) && len(components) != 0 &&
			strings.EqualFold(components[len(components)-1], legacyStateDir) {
			return true
		}
		components = append(components, part)
	}
	return false
}

func legacyPathOperand(value string) bool {
	scheme, _, hasScheme := strings.Cut(value, "://")
	// Non-file URLs are not path operands. A one-letter prefix can be a drive.
	return !hasScheme || !uriScheme.MatchString(scheme) || len(scheme) == 1 || strings.EqualFold(scheme, "file")
}

func legacyPathSeparator(r rune) bool { return r == '/' || r == '\\' }

var legacyActivationNames = []string{
	legacyStateDir, legacyMetadataDir, ".tesslignore", ".tileignore", "tessl.json", "tessl-lock.json", "tessl-package.json", "tile.json",
}

var extglobOperator = regexp.MustCompile(`[?*+@!][(]`)

// Check only the shared grammar: literal POSIX components, component-local
// * and ?, and recursive ** as a whole component. Punctuation like the ! in
// release! and plain parentheses is literal, unlike negation and extglobs.
func checkoutGlobParts(glob string) []string {
	if strings.HasPrefix(glob, "!") {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(glob, "./"), "/")
	for i, part := range parts {
		if !simpleGlobComponent(part) {
			return nil
		}
		parts[i] = strings.ToLower(part)
	}
	return parts
}

func simpleGlobComponent(part string) bool {
	return part != "" && part != "." && part != ".." && !strings.ContainsAny(part, `\:[]{}`) &&
		!strings.ContainsFunc(part, unicode.IsControl) && !extglobOperator.MatchString(part) &&
		(part == "**" || !strings.Contains(part, "**"))
}

func globComponentMatches(part, name string) bool {
	matches, _ := path.Match(part, name) // The component grammar excludes invalid path.Match syntax.
	return matches
}

// Pyright operands can name a mount even when they aren't checkout globs.
// Prefixes, alternate separators, and empty components grant no rewrite authority.
func namesLegacyMountGlob(value string) bool {
	return legacyPathOperand(value) && globNamesLegacyMount(strings.FieldsFunc(strings.ToLower(value), legacyPathSeparator))
}

// Look for a possible mount in written or lexically normalized components.
// A ** can consume zero components or supply a mount component. In the latter
// case require literal content in the other mount component so that ordinary
// recursive globs like docs/**/* are not treated as mount selectors.
func globNamesLegacyMount(parts []string) bool {
	type stateMatch uint8
	const (
		noStateDir stateMatch = iota
		recursiveStateDir
		writtenStateDir
		anchoredStateDir
	)
	var stateDirAtDepth []stateMatch
	for _, part := range parts {
		switch part {
		case ".":
			continue
		case "..":
			if len(stateDirAtDepth) != 0 {
				stateDirAtDepth = stateDirAtDepth[:len(stateDirAtDepth)-1]
			}
			continue
		}
		previous := noStateDir
		if len(stateDirAtDepth) != 0 {
			previous = stateDirAtDepth[len(stateDirAtDepth)-1]
		}
		if part == "**" {
			if previous == anchoredStateDir {
				return true // Recursion can supply plugins after a named .tessl selector.
			}
			// It can end with .tessl or consume nothing and preserve the prior match.
			stateDirAtDepth = append(stateDirAtDepth, max(previous, recursiveStateDir))
			continue
		}
		current := noStateDir
		if simpleGlobComponent(part) {
			anchored := strings.Trim(part, "*?") != ""
			if (previous >= writtenStateDir || previous == recursiveStateDir && anchored) && globComponentMatches(part, legacyStoreDir) {
				return true
			}
			if globComponentMatches(part, legacyStateDir) {
				current = writtenStateDir
				if anchored {
					current = anchoredStateDir
				}
			}
		}
		stateDirAtDepth = append(stateDirAtDepth, current)
	}
	return false
}

// Activation is in consumer-checkout coordinates, not in package inventory
// coordinates. Refuse patterns that might select checkout-root Tessl state,
// without assuming a host excludes dotfiles. Under ordinary checkout roots,
// also refuse explicit state names, directory selectors with literal content
// that could name a state directory, and supported globs that target a mount.
func activationScopeProblem(glob string) string {
	parts := checkoutGlobParts(glob)
	if parts == nil {
		return "rule activation uses unsupported glob syntax"
	}
	for index, part := range parts {
		for _, name := range legacyActivationNames {
			if part == name || (index == 0 && globComponentMatches(part, name)) {
				return "rule activation may select Tessl state"
			}
		}
		if strings.Trim(part, "*?") != "" &&
			(globComponentMatches(part, legacyStateDir) || globComponentMatches(part, legacyMetadataDir)) {
			return "rule activation may select a nested Tessl state directory"
		}
	}
	if globNamesLegacyMount(parts) {
		return "rule activation may select a nested Tessl mount"
	}
	return ""
}
