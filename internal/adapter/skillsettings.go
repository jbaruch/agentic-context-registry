package adapter

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

type grokSystemFilesKey struct{}

// WithGrokSystemFiles supplies the complete machine policy from the named
// directory for callers running with an isolated machine configuration.
func WithGrokSystemFiles(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, grokSystemFilesKey{}, dir)
}

type skillSettingsKey struct{}
type skillSettings struct {
	cursor func() (bool, error)
	grok   func() ([]string, error)
}

// WithSkillSettings shares each native settings read across one command's candidate layouts.
func WithSkillSettings(ctx context.Context) context.Context {
	return withSkillSettings(ctx, "/etc/grok")
}

func withSkillSettings(ctx context.Context, systemDir string) context.Context {
	if _, ok := ctx.Value(skillSettingsKey{}).(skillSettings); ok {
		return ctx
	}
	return context.WithValue(ctx, skillSettingsKey{}, skillSettings{
		cursor: sync.OnceValues(func() (bool, error) { return cursorThirdPartySkills(ctx) }),
		grok:   sync.OnceValues(func() ([]string, error) { return grokDisabledSkillTrees(ctx, systemDir) }),
	})
}

// skillDiscovery filters each selected agent’s native roots by its import settings.
func skillDiscovery(ctx context.Context, agents []string) (map[string][]string, map[string]error) {
	settings := WithSkillSettings(ctx).Value(skillSettingsKey{}).(skillSettings)
	readers := make(map[string][]string, len(agents))
	problems := map[string]error{}
	for _, agent := range agents {
		trees := skillReaders[agent]
		var disabled []string
		var err error
		switch agent {
		case "cursor":
			var on bool
			on, err = settings.cursor()
			if !on {
				disabled = skillSwitches["cursor"][0].trees
			}
		case "grok":
			disabled, err = settings.grok()
		}
		if err != nil {
			problems[agent] = err
			disabled = nil
			for _, setting := range skillSwitches[agent] {
				disabled = append(disabled, setting.trees...)
			}
		}
		readers[agent] = slices.DeleteFunc(slices.Clone(trees), func(tree string) bool {
			return slices.Contains(disabled, tree)
		})
	}
	return readers, problems
}

func cursorThirdPartySkills(ctx context.Context) (bool, error) {
	dir := os.Getenv("CURSOR_USER_DATA_DIR")
	if dir == "" {
		parent, err := os.UserConfigDir()
		if err != nil {
			return false, fmt.Errorf("locate Cursor user data: %w", err)
		}
		dir = filepath.Join(parent, "Cursor")
	}
	db := filepath.Join(dir, "User", "globalStorage", "state.vscdb")
	exists, err := regularSettingsFile(db)
	if err != nil {
		return false, err
	}
	if !exists {
		return true, nil
	}
	// Query only this key. SQL maps even a malformed value to a constant
	// so a diagnostic cannot expose anything else from Cursor's database.
	const query = `BEGIN; PRAGMA user_version; SELECT CASE CAST(value AS TEXT) WHEN 'true' THEN 'on' WHEN 'false' THEN 'off' ELSE 'invalid' END
FROM ItemTable WHERE key = 'cursor/thirdPartyExtensibilityEnabled'; COMMIT`
	out, err := exec.CommandContext(ctx, "sqlite3", "-batch", "-readonly", "-init", os.DevNull, "-cmd", ".timeout 2000", db, query).Output()
	if err != nil {
		return false, fmt.Errorf("read %s with sqlite3: %w", db, err)
	}
	version, value, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if version != "1" {
		return false, fmt.Errorf("unsupported Cursor settings schema in %s", db)
	}
	switch value {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid cursor/thirdPartyExtensibilityEnabled in %s", db)
	}
}

func grokDisabledSkillTrees(ctx context.Context, systemDir string) ([]string, error) {
	isolated, filesOnly := ctx.Value(grokSystemFilesKey{}).(string)
	if filesOnly {
		systemDir = isolated
	}
	dir := os.Getenv("GROK_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("locate Grok user config: %w", err)
		}
		dir = filepath.Join(home, ".grok")
	}
	onByHost := map[string]bool{"claude": true, "cursor": true}
	for _, path := range []string{
		filepath.Join(systemDir, "managed_config.toml"), filepath.Join(dir, "managed_config.toml"),
		filepath.Join(dir, "config.toml"),
	} {
		if err := readGrokSkillSettings(path, onByHost); err != nil {
			return nil, err
		}
	}
	requirements := map[string]bool{}
	for _, path := range []string{filepath.Join(dir, "requirements.toml"), filepath.Join(systemDir, "requirements.toml")} {
		if err := readGrokSkillSettings(path, requirements); err != nil {
			return nil, err
		}
	}
	if runtime.GOOS == "darwin" && !filesOnly {
		if err := readGrokManagedRequirements(ctx, requirements); err != nil {
			return nil, err
		}
	}
	var disabled []string
	for _, host := range []string{"claude", "cursor"} {
		on := onByHost[host]
		required, pinned := requirements[host]
		if pinned {
			on = required
		}
		key := "GROK_" + strings.ToUpper(host) + "_SKILLS_ENABLED"
		if value, ok := os.LookupEnv(key); ok {
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "true", "1", "yes", "on":
				on = true
			case "false", "0", "no", "off":
				on = false
			default:
				return nil, fmt.Errorf("invalid %s (expected true, false, 1 or 0)", key)
			}
			// Enterprise policy documents pins winning. Grok 1.0.116 also
			// accepts an environment override of a local requirements file.
			if pinned && on != required {
				return nil, fmt.Errorf("%s conflicts with compat.%s.skills in requirements.toml", key, host)
			}
		}
		if !on {
			disabled = append(disabled, "."+host+"/skills")
		}
	}
	return disabled, nil
}

// Grok 1.0.116 reads a base64 TOML payload from this macOS preference.
func readGrokManagedRequirements(ctx context.Context, requirements map[string]bool) error {
	const domain, key = "ai.x.grok", "requirements_toml_base64"
	// The native CLI uses CFPreferences. Reading the effective application
	// value also includes managed domains which have no user preference file.
	const readPreference = `ObjC.import("CoreFoundation");
function run([domain, key]) {
	const value = ObjC.unwrap(ObjC.castRefToObject($.CFPreferencesCopyAppValue($(key), $(domain))));
	if (value == null) return "-";
	if (!$.CFPreferencesAppValueIsForced($(key), $(domain)) || typeof value !== "string")
		throw Error("unresolved managed preference");
	return "base64:" + value;
}`
	out, err := exec.CommandContext(ctx, "osascript", "-l", "JavaScript", "-e", readPreference, domain, key).Output()
	if err != nil {
		return fmt.Errorf("read %s %s: %w", domain, key, err)
	}
	if strings.TrimSpace(string(out)) == "-" {
		return nil
	}
	payload, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "base64:")
	if !ok {
		return fmt.Errorf("unrecognized preference response for %s %s", domain, key)
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return fmt.Errorf("invalid base64 in %s %s", domain, key)
	}
	return parseGrokSkillSettings(domain+" "+key, data, requirements)
}

func readGrokSkillSettings(path string, onByHost map[string]bool) error {
	exists, err := regularSettingsFile(path)
	if err != nil || !exists {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return parseGrokSkillSettings(path, data, onByHost)
}

func parseGrokSkillSettings(path string, data []byte, onByHost map[string]bool) error {
	var config map[string]any
	if err := DecodeTOML(data, &config); err != nil {
		return fmt.Errorf("invalid TOML in %s", path)
	}
	for _, key := range []string{"version_overrides", "campaigns", "experiments"} {
		if hasCompatPatch(config[key]) {
			return fmt.Errorf("cannot resolve conditional compatibility settings in %s", path)
		}
	}
	for _, host := range []string{"claude", "cursor"} {
		var value any = config
		for _, key := range []string{"compat", host, "skills"} {
			table, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("invalid compat.%s.skills in %s", host, path)
			}
			value = table[key]
			if value == nil {
				break
			}
		}
		if value != nil {
			on, ok := value.(bool)
			if !ok {
				return fmt.Errorf("invalid compat.%s.skills in %s", host, path)
			}
			onByHost[host] = on
		}
	}
	return nil
}

// Grok chooses version, experiment and campaign patches at startup. An
// unrelated patch has no bearing on whether a skill directory is readable.
func hasCompatPatch(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		compat, _ := node["compat"].(map[string]any)
		for _, host := range []string{"claude", "cursor"} {
			options, _ := compat[host].(map[string]any)
			if options["skills"] != nil {
				return true
			}
		}
		for _, child := range node {
			if hasCompatPatch(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(node, hasCompatPatch)
	}
	return false
}

func regularSettingsFile(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular settings file", path)
	}
	return true, nil
}
