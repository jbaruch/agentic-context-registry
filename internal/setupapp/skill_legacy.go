package setupapp

import (
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// SHA-256 of git show v<VERSION>:internal/cli/SKILL.md for the receipt-less releases.
var legacyTemplates = map[string]string{
	"0.20.0": "0e07866ceab63a67a0641220c8272ace6b8ef436cd6150ef7da1cdf163bddd76",
	"0.20.1": "1b0568db69627746d13666fee93105c2e53ee043f7ef106abc2960e137dbbc4a",
	"0.21.0": "1b0568db69627746d13666fee93105c2e53ee043f7ef106abc2960e137dbbc4a",
	"0.22.0": "ffbbab00e2534952232a21fe8d261bde8fa4a73628b8e8a3d1cc0d042a24729d",
	"0.23.0": "983c569f7fb8b1627f60e5c04607a94ee5ad7c2341b342ef94b5febbe8dd5f55",
}

func matchesLegacyBundle(name, body, desired, hash string) bool {
	if body == desired {
		return true
	}
	if name == "references/cli.md" {
		// All receipt-less releases shipped the same CLI reference.
		return hash == "2271c73116cba3a410b344af37bd39ac9fbf0ee678a96a9a88da81700bb094c8"
	}
	version := skillVersion(body)
	if body == cli.BundledSkill(version) {
		return true
	}
	templateHash, ok := legacyTemplates[strings.TrimPrefix(version, "v")]
	if !ok {
		return false
	}
	field := "\n  acr-version: " + strconv.Quote(version) + "\n"
	template := strings.Replace(body, field, "\n  acr-version: {{VERSION}}\n", 1)
	return template != body && digest(template) == templateHash
}

func skillVersion(body string) string {
	fields, _, _ := adapter.ParseFrontmatter([]byte(body), "SKILL.md")
	metadata, _ := fields["metadata"].(map[string]any)
	version, _ := metadata["acr-version"].(string)
	return version
}
