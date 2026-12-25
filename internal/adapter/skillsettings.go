package adapter

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// skillDiscovery takes one snapshot per realization, so scoring every
// candidate layout and rendering its notices use the same settings.
func skillDiscovery(ctx context.Context, agents []string) (map[string][]string, map[string]error) {
	readers := make(map[string][]string, len(agents))
	problems := map[string]error{}
	for _, agent := range agents {
		trees := skillReaders[agent]
		var disabled []string
		var err error
		switch agent {
		case "cursor":
			var on bool
			on, err = cursorThirdPartySkills(ctx)
			if !on {
				disabled = skillSwitches["cursor"][0].trees
			}
		case "grok":
			disabled, err = grokDisabledSkillTrees()
		}
		if err != nil {
			problems[agent] = err
			readers[agent] = []string{OwnSkillTree(agent)}
			continue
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
	const query = `SELECT CASE CAST(value AS TEXT) WHEN 'true' THEN 'on' WHEN 'false' THEN 'off' ELSE 'invalid' END
FROM ItemTable WHERE key = 'cursor/thirdPartyExtensibilityEnabled'`
	out, err := exec.CommandContext(ctx, "sqlite3", "-batch", "-readonly", "-init", os.DevNull, db, query).Output()
	if err != nil {
		return false, fmt.Errorf("read %s with sqlite3: %w", db, err)
	}
	switch strings.TrimSpace(string(out)) {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid cursor/thirdPartyExtensibilityEnabled in %s", db)
	}
}

func grokDisabledSkillTrees() ([]string, error) {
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
		"/etc/grok/managed_config.toml", filepath.Join(dir, "managed_config.toml"),
		filepath.Join(dir, "config.toml"),
	} {
		if err := readGrokSkillSettings(path, onByHost); err != nil {
			return nil, err
		}
	}
	requirements := map[string]bool{}
	for _, path := range []string{filepath.Join(dir, "requirements.toml"), "/etc/grok/requirements.toml"} {
		if err := readGrokSkillSettings(path, requirements); err != nil {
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

func readGrokSkillSettings(path string, onByHost map[string]bool) error {
	exists, err := regularSettingsFile(path)
	if err != nil || !exists {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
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
