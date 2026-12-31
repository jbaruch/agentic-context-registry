package cli

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
)

//go:embed SKILL.md
var skillMarkdown string

// BundledSkill renders the skill entry point with the running build's version.
func BundledSkill(version string) string {
	return strings.Replace(skillMarkdown, "{{VERSION}}", strconv.Quote(version), 1)
}

// SkillCLIReference renders the shipped command inventory from the help text.
func SkillCLIReference() string {
	var reference strings.Builder
	reference.WriteString("# ACR CLI reference\n")
	for _, leaf := range Leaves() {
		var help string
		switch leaf.Command {
		case metaHelp:
			help = helpCommandHelp()
		case metaVersion:
			help = versionHelp()
		default:
			help = helpFor(Command(leaf.Command), leaf.Subcommand)
		}
		fmt.Fprintf(&reference, "\n## acr %s\n\n```text\n%s```\n", leaf, help)
	}
	fmt.Fprintf(&reference, `
## Exit codes

| Code | Meaning |
| --- | --- |
| %d | Success |
| %d | Operational failure |
| %d | Invalid command, option, argument, or dependency source |
| %d | Check found drift or verify could not confirm the recorded realization |
| %d | Refusal, such as a realization conflict or a foreign skill during setup |
`, ExitSuccess, ExitOperational, ExitUsage, ExitChanges, ExitConflict)
	return reference.String()
}
