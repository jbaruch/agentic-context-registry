package nativepath

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Validate applies Windows component rules to a slash-separated path.
// Callers supply the path kind for diagnostics and check relative path syntax separately.
func Validate(name, kind string) error {
	if !utf8.ValidString(name) {
		return fmt.Errorf("Windows %s path %q is not valid UTF-8", kind, name)
	}
	for component := range strings.SplitSeq(name, "/") {
		if name == "." {
			return nil
		}
		// Windows can allow extensions on DOS device names. Transactions
		// still reject those names, so check the stem as well.
		stem, _, _ := strings.Cut(component, ".")
		stem = strings.TrimRight(stem, " ")
		if !filepath.IsLocal(component) || strings.ContainsAny(component, `<>:"\|?*`) || strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ") ||
			(stem != "" && !filepath.IsLocal(stem)) {
			return fmt.Errorf("Windows %s path %q contains an unsupported component %q", kind, name, component)
		}
	}
	return nil
}
