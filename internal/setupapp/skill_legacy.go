package setupapp

import (
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// SHA-256 of each tagged CLI's skill show and skill show reference output.
// These are all releases that installed the skill without a receipt.
var legacySkillHashes = map[string]string{
	"c03727d656e1bbb3ed304bf81aa83b20e83fc32e13e20823c7780552a2454797": "SKILL.md",          // v0.20.0
	"64b00e8925d4671e2b40a792f12bb7e53ed38214ab8a1d3060a9d207fb54a37b": "SKILL.md",          // v0.20.1
	"b85409e3ba9d94454f237c6575866361f59eb7494a58ad83177d97c2774ffb6d": "SKILL.md",          // v0.21.0
	"cd5f85283c1ded3f575755beef797d9bf9bf26d31022a8f434e92d68915bd67f": "SKILL.md",          // v0.22.0
	"fd8a85a7ffbd599c910abcd6477238ae587acf700fd3044baf18df5d5d06d6be": "SKILL.md",          // v0.23.0
	"2271c73116cba3a410b344af37bd39ac9fbf0ee678a96a9a88da81700bb094c8": "references/cli.md", // v0.20.0–v0.23.0
}

func matchesLegacyBundle(name, body, desired, hash string) bool {
	if body == desired || legacySkillHashes[hash] == name {
		return true
	}
	if name == "SKILL.md" {
		_, tail, found := strings.Cut(body, "\n  acr-version: ")
		if found {
			line, _, _ := strings.Cut(tail, "\n")
			version, err := strconv.Unquote(line)
			return err == nil && body == cli.BundledSkill(version)
		}
	}
	return false
}
