package cli

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

// MaxProjectReviewSkills bounds the native sessions started by one project review.
const MaxProjectReviewSkills = 100

type commandSpec struct {
	command             Command
	usage               string
	summary             string
	minimumArguments    int
	maximumArguments    int
	allowDryRun         bool
	allowLockOnly       bool
	allowTrack          bool
	allowNonInteractive bool
	allowAgents         bool
	allowFreshness      bool
	allowPolicy         bool
	allowDowngrade      bool
	allowRepository     bool
	allowMigration      bool
	// subcommands lists the exact leaves this command accepts as its first
	// positional argument. An empty list means the command is its own leaf.
	subcommands []string
	// subcommandNoun names a subcommand in this command's refusal.
	subcommandNoun string
}

var commandOrder = []Command{
	CommandInit,
	CommandInstall,
	CommandCheck,
	CommandVerify,
	CommandRealize,
	CommandList,
	CommandOutdated,
	CommandFreshness,
	CommandUpdate,
	CommandResume,
	CommandUninstall,
	CommandValidate,
	CommandSkill,
	CommandLint,
	CommandEval,
	CommandReview,
	CommandPublish,
	CommandMigrate,
	CommandPrepareExclusion,
	CommandReconcileExclusion,
}

var commandSpecs = map[Command]commandSpec{
	CommandPrepareExclusion: {
		command: CommandPrepareExclusion,
		usage:   "acr prepare-exclusion",
		summary: "Roll back an interrupted update before removing a linked Git worktree",
	},
	CommandReconcileExclusion: {
		command:          CommandReconcileExclusion,
		usage:            "acr reconcile-exclusion DIGEST",
		summary:          "Remove the recovery record after Git removes the prepared worktree",
		minimumArguments: 1,
		maximumArguments: 1,
	},
	CommandInit: {
		command:             CommandInit,
		usage:               "acr init [--agent NAME] [--freshness POLICY] [--track] [--non-interactive] [--dry-run]",
		summary:             "Set up or change this project’s agents",
		allowDryRun:         true,
		allowTrack:          true,
		allowNonInteractive: true,
		allowAgents:         true,
		allowFreshness:      true,
	},
	CommandInstall: {
		command:             CommandInstall,
		usage:               "acr install [SOURCE[@VERSION] | PATH] [--hold | --pin | --if-missing] [--agent NAME] [--freshness POLICY] [--non-interactive] [--lock-only] [--dry-run]",
		summary:             "Install a package or all dependencies in agents.yaml",
		maximumArguments:    1,
		allowDryRun:         true,
		allowLockOnly:       true,
		allowNonInteractive: true,
		allowAgents:         true,
		allowFreshness:      true,
		allowDowngrade:      true,
	},
	CommandRealize: {
		command:             CommandRealize,
		usage:               "acr realize [--agent NAME | --track] [--dry-run] [--non-interactive]",
		summary:             "Write agent files from the lock file",
		allowDryRun:         true,
		allowTrack:          true,
		allowAgents:         true,
		allowNonInteractive: true,
	},
	CommandVerify: {
		command: CommandVerify,
		usage:   "acr verify",
		summary: "Compare tracked agent files with their recorded state offline",
	},
	CommandList: {
		command: CommandList,
		usage:   "acr list",
		summary: "List declared and resolved dependencies",
	},
	CommandOutdated: {
		command: CommandOutdated,
		usage:   "acr outdated",
		summary: "Check dependencies tracking 'latest' for newer stable releases",
	},
	CommandFreshness: {
		command:          CommandFreshness,
		usage:            "acr freshness run [--policy POLICY]",
		summary:          "Run the throttled session-start freshness policy",
		minimumArguments: 1,
		maximumArguments: 1,
		allowPolicy:      true,
		subcommands:      []string{"run"},
		subcommandNoun:   "freshness subcommand",
	},
	CommandUpdate: {
		command:             CommandUpdate,
		usage:               "acr update [SOURCE] [--lock-only] [--dry-run] [--non-interactive]",
		summary:             "Update one dependency or all eligible dependencies",
		maximumArguments:    1,
		allowDryRun:         true,
		allowLockOnly:       true,
		allowNonInteractive: true,
	},
	CommandResume: {
		command:          CommandResume,
		usage:            "acr resume SOURCE [--dry-run]",
		summary:          "Clear a rollback hold and resume latest",
		minimumArguments: 1,
		maximumArguments: 1,
		allowDryRun:      true,
	},
	CommandUninstall: {
		command:             CommandUninstall,
		usage:               "acr uninstall SOURCE [--lock-only] [--dry-run] [--non-interactive]",
		summary:             "Remove a dependency and its owned artifacts",
		minimumArguments:    0, // An uninstall without SOURCE names the installed sources instead.
		maximumArguments:    1,
		allowDryRun:         true,
		allowLockOnly:       true,
		allowNonInteractive: true,
	},
	CommandCheck: {
		command:     CommandCheck,
		usage:       "acr check [--agent NAME]",
		summary:     "Preview changes to agent files without writing them",
		allowAgents: true,
	},
	CommandValidate: {
		command:          CommandValidate,
		usage:            "acr validate [PACKAGE_DIR]",
		summary:          "Validate an authored package and its distribution files",
		maximumArguments: 1,
	},
	CommandSkill: {
		command:          CommandSkill,
		usage:            "acr skill show [reference]\n  acr skill setup [--agent NAME]... [--project] [--dry-run] [--force] [--replace-edited] [--json]\n  acr skill status [--agent NAME]... [--project] [--json]\n  acr skill remove [--agent NAME]... [--project] [--dry-run] [--json]",
		summary:          "Print or manage the bundled ACR agent skill",
		minimumArguments: 1,
		maximumArguments: 2,
		allowAgents:      true,
		allowDryRun:      true,
		subcommands:      []string{"show", "setup", "status", "remove"},
		subcommandNoun:   "skill subcommand",
	},
	CommandLint: {
		command:          CommandLint,
		usage:            "acr lint [PATH] [--root PATH] [--max-lines N] [--json]",
		summary:          "Check project skills or one skill's frontmatter and local references offline",
		maximumArguments: 1,
	},
	CommandEval: {
		command:          CommandEval,
		usage:            "acr eval [PATH] [--skill NAME] [--runner AGENT] [--repeats N] [--json]",
		summary:          "Validate package evals and preview agent invocations offline",
		maximumArguments: 1,
	},
	CommandReview: {
		command:          CommandReview,
		usage:            "acr review [PATH] [--runner AGENT [--model NAME]] [--json]",
		summary:          "List available review runners or score project skills with an explicitly selected runner",
		maximumArguments: 1,
	},
	CommandPublish: {
		command:          CommandPublish,
		usage:            "acr publish [PATH] [--dry-run]",
		summary:          "Publish an immutable release from a clean Git checkout tagged for the package version",
		maximumArguments: 1,
		allowDryRun:      true,
	},
	CommandMigrate: {
		command:             CommandMigrate,
		usage:               "acr migrate tessl [--freshness install] [--mapping-file PATH] [--map FROM=SOURCE[@REQUESTED]] [--vendor-unmapped] [--finalize] [--accept-reviewed-changes TOKEN] [--non-interactive] [--dry-run]\n  acr migrate tessl-plugin [PATH] [--dry-run] [--repository URL] [--acr-only [--package-version SEMVER] [--conversion-input PATH]]",
		summary:             "Migrate a Tessl consumer project or plugin package",
		minimumArguments:    1,
		maximumArguments:    2,
		allowDryRun:         true,
		allowNonInteractive: true,
		allowRepository:     true,
		allowMigration:      true,
		subcommands:         []string{"tessl", "tessl-plugin"},
		subcommandNoun:      "migration target",
	},
}

type parsedFlags struct {
	options           [][]string
	output            OutputFormat
	projectDirectory  string
	dryRun            bool
	lockOnly          bool
	track             bool
	nonInteractive    bool
	agents            []string
	freshness         FreshnessPolicy
	freshnessExplicit bool
	downgrade         DowngradeChoice
	help              bool
	repository        string
	acrOnly           bool
	packageVersion    string
	conversionInput   string
	mappingFile       string
	mappings          []string
	finalize          bool
	vendorUnmapped    bool
	acceptReviewed    string
	ifMissing         bool
	skillProject      bool
	skillForce        bool
	replaceEdited     bool
	skillPackageRoot  string
	skillMaxLines     int
	skillReviewRunner string
	skillReviewModel  string
	evalSkill         string
	evalRunner        string
	evalRepeats       int
}

// Keep the caller's spelling unless lexical cleaning would select another
// directory. A local package path can depend on the project's symlink alias.
func selectedProject(value string) string {
	if filepath.Separator != '/' || !strings.Contains("/"+value+"/", "/../") {
		return value
	}
	raw := value
	if !filepath.IsAbs(raw) {
		cwd, err := os.Getwd()
		if err != nil {
			return value
		}
		raw = cwd + "/" + raw
	}
	dir := strings.TrimRight(raw, "/")
	info, err := os.Stat(dir)
	for os.IsNotExist(err) {
		parent, name := filepath.Split(dir)
		if name == ".." || parent == "" {
			return raw // Opening this fails. Cleaning it could name another project.
		}
		dir = strings.TrimRight(parent, "/")
		info, err = os.Stat(dir)
	}
	if err == nil && info.IsDir() {
		if clean, err := os.Stat(filepath.Clean(dir)); err != nil || !os.SameFile(info, clean) {
			if physical, err := filepath.EvalSymlinks(dir); err == nil {
				return physical + raw[len(dir):]
			}
		}
	}
	return value
}

func parseInvocation(command Command, args []string, capture ...*commandLine) (Invocation, bool, error) {
	spec := commandSpecs[command]
	flags, positionals, err := parseFlags(spec, args)
	if err != nil {
		return Invocation{}, false, err
	}
	line := commandLine{command: command, project: cmp.Or(flags.projectDirectory, "."), options: flags.options, operands: positionals}
	if len(capture) != 0 {
		*capture[0] = line
	}
	if flags.help {
		return Invocation{}, true, nil
	}
	if len(positionals) < spec.minimumArguments || len(positionals) > spec.maximumArguments {
		err := usageError("usage: %s", spec.usage)
		err.TextMessage = "usage: " + spec.usage
		return Invocation{}, false, err
	}
	if len(flags.agents) > 1 && slices.Contains(flags.agents, AllAgents) {
		return Invocation{}, false, usageError("--agent all selects every detected agent and cannot be combined with another --agent\npass --agent all alone or name each agent")
	}
	if command == CommandRealize && flags.track && len(flags.agents) != 0 {
		return Invocation{}, false, usageError("--track requires a full realization\nremove --agent")
	}

	invocation := Invocation{
		Command:                command,
		ProjectDirectory:       cmp.Or(flags.projectDirectory, "."),
		explicitDefaultProject: flags.projectDirectory == ".",
		Output:                 flags.output,
		DryRun:                 flags.dryRun,
		LockOnly:               flags.lockOnly,
		Track:                  flags.track,
		NonInteractive:         flags.nonInteractive,
		IfMissing:              flags.ifMissing,
		Agents:                 flags.agents,
		Freshness:              flags.freshness,
		FreshnessExplicit:      flags.freshnessExplicit,
		MappingFile:            flags.mappingFile,
		Mappings:               flags.mappings,
		Finalize:               flags.finalize,
		VendorUnmapped:         flags.vendorUnmapped,

		AcceptReviewedChanges: flags.acceptReviewed,
	}

	if len(spec.subcommands) != 0 && !acceptsSubcommand(spec, positionals[0]) {
		err := usageError("unsupported %s %q\nusage: ", spec.subcommandNoun, positionals[0])
		err.Message += spec.usage
		err.TextMessage += spec.usage
		return Invocation{}, false, err
	}

	switch command {
	case CommandSkill:
		invocation.Subcommand = positionals[0]
		if invocation.Subcommand == "setup" && flags.skillProject && len(positionals) == 2 {
			if os.PathSeparator == '\\' {
				return Invocation{}, false, usageError("Run acr skill show to read the bundled skill. For setup, use --project from an existing project directory on macOS or Linux")
			}
			// Shell cd processes ".." logically, so give it an existing physical directory.
			// Abs would clean the path; selectedProject already returns an absolute, uncleaned one when ".." matters.
			dir, err := selectedProject(positionals[1]), error(nil)
			if !filepath.IsAbs(dir) {
				dir, err = filepath.Abs(dir)
			}
			if err == nil && positionals[1] != "" {
				if dir, err := filepath.EvalSymlinks(dir); err == nil {
					words := []string{"acr", "skill", "setup", "--project"}
					for _, option := range flags.options {
						words = append(words, option...)
					}
					return Invocation{}, false, usageError("--project is a switch that uses the current directory.\nRun %s && %s", diagnostic.ShellCommand("cd", dir), diagnostic.ShellCommand(words...))
				}
			}
		}
		show := invocation.Subcommand == "show"
		if len(positionals) == 2 && (!show || positionals[1] != "reference") ||
			show && (flags.skillProject || len(flags.agents) != 0 || flags.output == OutputJSON) ||
			(flags.skillForce || flags.replaceEdited) && invocation.Subcommand != "setup" ||
			flags.dryRun && (show || invocation.Subcommand == "status") ||
			slices.Contains(flags.agents, AllAgents) {
			err := usageError("usage: %s", spec.usage)
			err.TextMessage = "unsupported arguments for acr skill " + invocation.Subcommand + "\nusage: " + spec.usage
			return Invocation{}, false, err
		}
		invocation.SkillReference = len(positionals) == 2
		invocation.SkillProject = flags.skillProject
		invocation.SkillForce = flags.skillForce
		invocation.SkillReplaceEdited = flags.replaceEdited
	case CommandLint, CommandReview:
		if len(positionals) != 0 {
			if positionals[0] == "" {
				return Invocation{}, false, usageError("provide a SKILL.md path or skill directory")
			}
			invocation.SkillPath = positionals[0]
		}
		invocation.SkillPackageRoot = flags.skillPackageRoot
		invocation.SkillMaxLines = flags.skillMaxLines
		if flags.skillReviewModel != "" && flags.skillReviewRunner == "" {
			return Invocation{}, false, usageError("--model requires --runner AGENT\nchoose AGENT from acr review, then run %s", line.withReviewRunner("AGENT"))
		}
		invocation.SkillReviewRunner = flags.skillReviewRunner
		invocation.SkillReviewModel = flags.skillReviewModel
	case CommandInstall:
		if flags.ifMissing && (len(positionals) != 1 || flags.downgrade != DowngradeUnset) {
			return Invocation{}, false, usageError("--if-missing requires one SOURCE and cannot combine with --hold or --pin")
		}
		if len(positionals) == 0 {
			if flags.downgrade != DowngradeUnset {
				return Invocation{}, false, usageError("--%s requires an explicit SOURCE@VERSION\nusage: %s", flags.downgrade, spec.usage)
			}
			invocation.Reconcile = true
			break
		}
		local, localPath, pathErr := parseLocalPath(positionals[0])
		if pathErr != nil {
			return Invocation{}, false, pathErr
		}
		if local {
			if flags.ifMissing || flags.downgrade != DowngradeUnset {
				return Invocation{}, false, usageError("local path installs do not accept --hold, --pin, or --if-missing")
			}
			invocation.LocalPath = localPath
			break
		}
		invocation.Source, invocation.RequestedVersion, err = parseInstallSource(positionals[0])
		if err != nil {
			return Invocation{}, false, err
		}
		if flags.downgrade == DowngradeHold && packageref.SkillsSHSource.MatchString(invocation.Source) {
			return Invocation{}, false, Error{Code: CodeHoldUnsupported, ExitCode: ExitUsage}.WithMessage("skills-sh commits are unordered\nuse --pin with a full commit")
		}
		if flags.downgrade != DowngradeUnset && invocation.RequestedVersion == "latest" {
			return Invocation{}, false, usageError("--%s requires an explicit version\nSOURCE without @VERSION requests latest", flags.downgrade)
		}
		invocation.Downgrade = flags.downgrade
	case CommandUpdate, CommandResume, CommandUninstall:
		if len(positionals) != 0 {
			invocation.Source = defaultDependencySource(positionals[0])
		}
	case CommandReconcileExclusion:
		invocation.ExclusionFenceHash = positionals[0]
	case CommandEval:
		invocation.EvalSkill = flags.evalSkill
		invocation.EvalRunner = flags.evalRunner
		invocation.EvalRepeats = cmp.Or(flags.evalRepeats, 3)
		invocation.explicitDefaultRepeats = flags.evalRepeats == 3
		fallthrough
	case CommandValidate:
		invocation.ValidationPath = "."
		if len(positionals) != 0 {
			invocation.ValidationPath = positionals[0]
		}
	case CommandPublish:
		invocation.PublicationPath = "."
		if len(positionals) != 0 {
			invocation.PublicationPath = positionals[0]
		}
	case CommandMigrate:
		if len(flags.agents) > 0 {
			if positionals[0] == "tessl" {
				return Invocation{}, false, usageError("--agent is not supported by acr migrate tessl: consumer migration selects agents from existing Tessl native output. Rerun without --agent\nafter migration, select realization agents in agents.yaml or with %s.", ProjectCommand(line.project, "acr", "init", "--agent", "NAME"))
			}
			if len(flags.agents) == 1 && (flags.agents[0] == "codex" || flags.agents[0] == "claude") {
				return Invocation{}, false, usageError("--agent is no longer supported by acr migrate tessl-plugin: ACR no longer runs agents. Rerun without --agent\nfiles that need manual migration are listed in the refusal.")
			}
			return Invocation{}, false, unsupportedFlagError(spec, "--agent")
		}
		switch positionals[0] {
		case "tessl":
			if len(positionals) != 1 {
				return Invocation{}, false, usageError("usage: acr migrate tessl [--non-interactive] [--dry-run]")
			}
			if flags.acrOnly || flags.packageVersion != "" {
				return Invocation{}, false, usageError("--acr-only and --package-version are only supported by acr migrate tessl-plugin")
			}
			if flags.conversionInput != "" {
				return Invocation{}, false, usageError("--conversion-input is only supported by acr migrate tessl-plugin --acr-only")
			}
			if flags.repository != "" {
				return Invocation{}, false, usageError("--repository is only supported by acr migrate tessl-plugin")
			}
			// Acceptance authorizes removal, so it is meaningless — and must
			// never look meaningful — without the removal it authorizes.
			if flags.acceptReviewed != "" && !flags.finalize {
				return Invocation{}, false, usageError("--accept-reviewed-changes requires --finalize\nit accepts reviewed differences for finalization only")
			}
			invocation.Subcommand = "tessl"
		case "tessl-plugin":
			if flags.freshnessExplicit {
				return Invocation{}, false, usageError("--freshness is only supported by acr migrate tessl")
			}
			if flags.nonInteractive {
				return Invocation{}, false, usageError("--non-interactive is not supported by acr migrate tessl-plugin\nremove the flag")
			}
			if flags.mappingFile != "" || len(flags.mappings) != 0 || flags.finalize || flags.vendorUnmapped || flags.acceptReviewed != "" {
				return Invocation{}, false, usageError("--mapping-file, --map, --vendor-unmapped, --finalize, and --accept-reviewed-changes are only supported by acr migrate tessl")
			}
			if flags.packageVersion != "" && !flags.acrOnly {
				return Invocation{}, false, usageError("--package-version requires --acr-only")
			}
			if flags.conversionInput != "" && !flags.acrOnly {
				return Invocation{}, false, usageError("--conversion-input requires --acr-only")
			}
			if flags.acrOnly && flags.repository == "" {
				return Invocation{}, false, usageError("--acr-only requires explicit --repository https://github.com/OWNER/REPO")
			}
			invocation.ACROnly, invocation.PackageVersion = flags.acrOnly, flags.packageVersion
			invocation.ConversionInput = flags.conversionInput
			invocation.Subcommand = "tessl-plugin"
			invocation.PublicationPath = "."
			if len(positionals) == 2 {
				invocation.PublicationPath = positionals[1]
			}
			invocation.Repository = flags.repository
		}
	case CommandFreshness:
		invocation.Subcommand = positionals[0]
	}

	return invocation, false, nil
}

func acceptsSubcommand(spec commandSpec, value string) bool {
	for _, subcommand := range spec.subcommands {
		if subcommand == value {
			return true
		}
	}
	return false
}

// Leaf is one executable acr invocation: a command, and the subcommand it
// requires when the command has one.
type Leaf struct {
	Command    string
	Subcommand string
}

// String returns the leaf as a user types it, without options.
func (leaf Leaf) String() string {
	if leaf.Subcommand == "" {
		return leaf.Command
	}
	return leaf.Command + " " + leaf.Subcommand
}

// Args returns the argument prefix that selects this leaf.
func (leaf Leaf) Args() []string {
	if leaf.Subcommand == "" {
		return []string{leaf.Command}
	}
	return []string{leaf.Command, leaf.Subcommand}
}

// Leaves returns every executable leaf of the shipped command surface.
func Leaves() []Leaf {
	leaves := make([]Leaf, 0, len(commandSpecs)+len(metaCommandOrder))
	for _, command := range dispatchableCommands() {
		subcommands := commandSpecs[command].subcommands
		if len(subcommands) == 0 {
			leaves = append(leaves, Leaf{Command: string(command)})
			continue
		}
		for _, subcommand := range subcommands {
			leaves = append(leaves, Leaf{Command: string(command), Subcommand: subcommand})
		}
	}
	for _, meta := range metaCommandOrder {
		leaves = append(leaves, Leaf{Command: meta.name})
	}
	return leaves
}

// dispatchableCommands returns every command commandFor accepts, in display
// order: the curated order first, then any command registered without one, so
// registering a command is enough to make it visible to help and the inventory.
func dispatchableCommands() []Command {
	commands := make([]Command, 0, len(commandSpecs))
	ordered := make(map[Command]bool, len(commandOrder))
	for _, command := range commandOrder {
		if _, dispatchable := commandSpecs[command]; !dispatchable || ordered[command] {
			continue
		}
		ordered[command] = true
		commands = append(commands, command)
	}
	unordered := make([]string, 0, len(commandSpecs))
	for command := range commandSpecs {
		if !ordered[command] {
			unordered = append(unordered, string(command))
		}
	}
	sort.Strings(unordered)
	for _, command := range unordered {
		commands = append(commands, Command(command))
	}
	return commands
}

func parseFlags(spec commandSpec, args []string) (parsedFlags, []string, error) {
	flags := parsedFlags{output: OutputText}
	positionals := make([]string, 0, len(args))

	for index := 0; index < len(args); index++ {
		start := index
		argument := args[index]
		if argument == "--" {
			positionals = append(positionals, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(argument, "-") || argument == "-" {
			positionals = append(positionals, argument)
			continue
		}

		name, inlineValue, hasInlineValue := strings.Cut(argument, "=")
		switch name {
		case "--help", "-h":
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("%s does not accept a value\nremove the value", name)
			}
			flags.help = true
		case "--json":
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--json does not accept a value\nremove the value")
			}
			flags.output = OutputJSON
		case "--project":
			if spec.command == CommandSkill {
				if hasInlineValue {
					err := usageError("--project does not accept a value for acr skill")
					err.TextMessage += "\npass --project alone from the project directory"
					return parsedFlags{}, nil, err
				}
				flags.skillProject = true
				continue
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			flags.projectDirectory = value
			// Review, lint and eval clean ".." before following symlinks.
			if spec.command != CommandReview && spec.command != CommandLint && spec.command != CommandEval {
				flags.projectDirectory = selectedProject(value)
			}
		case "--root", "--max-lines", "--runner", "--model", "--skill", "--repeats":
			if !(spec.command == CommandEval && (name == "--skill" || name == "--repeats" || name == "--runner") ||
				spec.command == CommandReview && (name == "--runner" || name == "--model") ||
				spec.command == CommandLint && (name == "--root" || name == "--max-lines")) {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			switch name {
			case "--root":
				flags.skillPackageRoot = value
			case "--max-lines":
				limit, err := strconv.Atoi(value)
				if err != nil || limit < 1 {
					return parsedFlags{}, nil, usageError("--max-lines must be a positive integer")
				}
				flags.skillMaxLines = limit
			case "--skill":
				flags.evalSkill = value
			case "--repeats":
				repeats, err := strconv.Atoi(value)
				if err != nil || repeats < 3 || repeats > 5 {
					return parsedFlags{}, nil, usageError("--repeats requires 3, 4 or 5")
				}
				flags.evalRepeats = repeats
			case "--model":
				if !ValidReviewModel(value) {
					return parsedFlags{}, nil, usageError("invalid --model value\nuse a nonempty model name of at most 100 bytes without whitespace, control characters or a leading hyphen")
				}
				flags.skillReviewModel = value
			case "--runner":
				if spec.command == CommandEval {
					flags.evalRunner = value
					continue
				}
				if flags.skillReviewRunner != "" {
					return parsedFlags{}, nil, usageError("review accepts one --runner\nchoose one runner listed by acr review")
				}
				flags.skillReviewRunner = value
			}
		case "--dry-run":
			if !spec.allowDryRun {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--dry-run does not accept a value\nremove the value")
			}
			flags.dryRun = true
		case "--lock-only":
			if !spec.allowLockOnly {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--lock-only does not accept a value\nremove the value")
			}
			flags.lockOnly = true
		case "--track":
			if !spec.allowTrack {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--track does not accept a value\nremove the value")
			}
			flags.track = true
		case "--non-interactive":
			if !spec.allowNonInteractive {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--non-interactive does not accept a value\nremove the value")
			}
			flags.nonInteractive = true
		case "--mapping-file":
			if !spec.allowMigration {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			if flags.mappingFile != "" && flags.mappingFile != value {
				return parsedFlags{}, nil, usageError("--mapping-file may be specified only once")
			}
			flags.mappingFile = value
		case "--map":
			if !spec.allowMigration {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			from, _, found := strings.Cut(value, "=")
			if !found || from == "" {
				return parsedFlags{}, nil, usageError("invalid --map %q\nuse FROM=github:owner/repository[@REQUESTED]", value)
			}
			for _, prior := range flags.mappings {
				priorFrom, _, _ := strings.Cut(prior, "=")
				if priorFrom == from && prior != value {
					return parsedFlags{}, nil, usageError("--map for %s is specified more than once with different values", from)
				}
			}
			flags.mappings = append(flags.mappings, value)
		case "--finalize":
			if !spec.allowMigration {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--finalize does not accept a value\nremove the value")
			}
			flags.finalize = true
		case "--accept-reviewed-changes":
			if !spec.allowMigration {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			if flags.acceptReviewed != "" && flags.acceptReviewed != value {
				return parsedFlags{}, nil, usageError("--accept-reviewed-changes may be specified only once")
			}
			flags.acceptReviewed = value
		case "--vendor-unmapped":
			if !spec.allowMigration {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--vendor-unmapped does not accept a value\nremove the value")
			}
			flags.vendorUnmapped = true
		case "--hold", "--pin":
			if !spec.allowDowngrade {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("%s does not accept a value\nremove the value", name)
			}
			choice := DowngradeChoice(strings.TrimPrefix(name, "--"))
			if flags.downgrade != DowngradeUnset && flags.downgrade != choice {
				return parsedFlags{}, nil, usageError("--hold and --pin are mutually exclusive\nchoose a temporary rollback or a permanent pin")
			}
			flags.downgrade = choice
		case "--if-missing":
			if spec.command != CommandInstall {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue || flags.ifMissing {
				return parsedFlags{}, nil, usageError("--if-missing is a single boolean flag")
			}
			flags.ifMissing = true
		case "--agent":
			if !spec.allowAgents && spec.command != CommandMigrate {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			flags.agents = append(flags.agents, value)
		case "--freshness":
			if !spec.allowFreshness && spec.command != CommandMigrate {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			if spec.command == CommandMigrate && value != string(FreshnessInstall) {
				return parsedFlags{}, nil, usageError("use --freshness install or omit --freshness to keep the project policy")
			}
			flags.freshness, err = parseFreshness(value)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			flags.freshnessExplicit = true
		case "--policy":
			if !spec.allowPolicy {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			flags.freshness, err = parseFreshness(value)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			flags.freshnessExplicit = true
		case "--acr-only":
			if !spec.allowRepository {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			if hasInlineValue {
				return parsedFlags{}, nil, usageError("--acr-only does not accept a value")
			}
			flags.acrOnly = true
		case "--package-version":
			if !spec.allowRepository {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			if flags.packageVersion != "" && flags.packageVersion != value {
				return parsedFlags{}, nil, usageError("--package-version may be specified only once")
			}
			index, flags.packageVersion = next, value
		case "--conversion-input":
			if spec.command != CommandMigrate {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			if value == "" || flags.conversionInput != "" {
				return parsedFlags{}, nil, usageError("--conversion-input requires one non-empty file path")
			}
			index, flags.conversionInput = next, value
		case "--repository":
			if !spec.allowRepository {
				return parsedFlags{}, nil, unsupportedFlagError(spec, name)
			}
			value, next, err := flagValue(args, index, inlineValue, hasInlineValue, name)
			if err != nil {
				return parsedFlags{}, nil, err
			}
			index = next
			flags.repository = value
		default:
			if spec.command == CommandSkill && (name == "--force" || name == "--replace-edited") {
				if hasInlineValue {
					return parsedFlags{}, nil, usageError("%s does not accept a value\nremove the value", name)
				}
				if name == "--force" {
					flags.skillForce = true
				} else {
					flags.replaceEdited = true
				}
				flags.options = append(flags.options, args[start:index+1])
				continue
			}
			return parsedFlags{}, nil, usageError("unknown flag %q for %s\nrun 'acr %s --help' for supported options", name, spec.command, spec.command)
		}
		flags.options = append(flags.options, args[start:index+1])
	}

	return flags, positionals, nil
}

func unsupportedFlagError(spec commandSpec, name string) error {
	return usageError("%s is not supported by %s\nrun 'acr %s --help' for supported options", name, spec.command, spec.command)
}

// ValidReviewModel checks the single argument passed to the native reviewer.
func ValidReviewModel(name string) bool {
	return name != "" && len(name) <= 100 && !strings.HasPrefix(name, "-") &&
		strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func flagValue(args []string, index int, inlineValue string, hasInlineValue bool, name string) (string, int, error) {
	if hasInlineValue {
		if inlineValue == "" {
			return "", index, usageError("%s requires a non-empty value", name)
		}
		return inlineValue, index, nil
	}
	if index+1 >= len(args) || strings.HasPrefix(args[index+1], "-") {
		return "", index, usageError("%s requires a value", name)
	}
	if args[index+1] == "" {
		return "", index, usageError("%s requires a non-empty value", name)
	}
	return args[index+1], index + 1, nil
}

func parseFreshness(value string) (FreshnessPolicy, error) {
	policy := FreshnessPolicy(value)
	switch policy {
	case FreshnessOutdated, FreshnessInstall, FreshnessNone:
		return policy, nil
	default:
		return "", usageError("invalid freshness policy %q\nuse outdated, install, or none", value)
	}
}

var unqualifiedGitHubSource = regexp.MustCompile(`^` + packageref.GitHubRepositoryPattern + `(?:#` + packageref.GitHubPluginSlugPattern + `)?$`)

// defaultDependencySource expands only CLI dependency operands. Stored sources
// and migration mappings must still supply their explicit scheme.
func defaultDependencySource(source string) string {
	if unqualifiedGitHubSource.MatchString(source) {
		return "github:" + source
	}
	return source
}

func parseInstallSource(value string) (string, string, error) {
	if value == "" {
		return "", "", usageError("install source must not be empty\nprovide SOURCE or omit SOURCE to reconcile declared dependencies")
	}
	if strings.Count(value, "@") > 1 {
		return "", "", usageError("install source must use SOURCE@VERSION and VERSION must not contain @")
	}
	separator := strings.LastIndex(value, "@")
	if separator < 0 {
		return defaultDependencySource(value), "latest", nil
	}
	if separator == 0 || separator == len(value)-1 {
		return "", "", usageError("install source must use SOURCE@VERSION with non-empty values")
	}
	source, requested := value[:separator], value[separator+1:]
	if strings.HasPrefix(source, "skills-sh:") && !packageref.FullCommit.MatchString(requested) {
		return "", "", usageError("skills-sh requires a full lowercase commit after @\nomit the suffix to track the default branch")
	}
	if strings.HasPrefix(source, "tessl:") && requested != "latest" && !packageref.TesslVersion.MatchString(requested) {
		return "", "", usageError("Tessl requires latest or an exact semantic version, for example tessl:workspace/package@1.2.3")
	}
	return defaultDependencySource(source), requested, nil
}

func commandFor(value string) (Command, bool) {
	command := Command(value)
	_, ok := commandSpecs[command]
	return command, ok
}

// UsageLine returns the one-line usage of a command.
func UsageLine(command Command) string { return commandSpecs[command].usage }

func helpFor(command Command, operands ...string) string {
	spec := commandSpecs[command]
	producer := command == CommandMigrate && len(operands) > 0 && operands[0] == "tessl-plugin"
	if producer {
		_, spec.usage, _ = strings.Cut(spec.usage, "\n  ")
		spec.summary = "Convert a Tessl plugin package"
		spec.allowMigration, spec.allowNonInteractive = false, false
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "Usage:\n  %s\n\n%s.\n\nOptions:\n", spec.usage, spec.summary)
	if command == CommandSkill {
		builder.WriteString("  --agent NAME        Select an agent (repeatable; default: detected agents or project selection)\n")
		builder.WriteString("  --project           Use the current project instead of the user account\n")
		builder.WriteString("  --dry-run           Preview setup or removal without writing\n")
		builder.WriteString("  --force             Preserve personal files (also the default)\n")
		builder.WriteString("  --replace-edited    Replace an edited ACR SKILL.md during setup\n")
		builder.WriteString("  --json              Emit machine-readable lifecycle results\n")
		builder.WriteString("  -h, --help          Show command help\n")
		return builder.String()
	}
	builder.WriteString("  --json              Emit machine-readable JSON\n")
	builder.WriteString("  --project PATH      Use PATH as the project directory (default .)\n")
	if command == CommandLint {
		builder.WriteString("  PATH                Check one SKILL.md or skill directory (default: all project skills)\n")
		builder.WriteString("  --root PATH         Set the package root for links and inline scripts/ or references/ paths\n")
		builder.WriteString("  --max-lines N       Flag skills longer than N lines\n")
	}
	if command == CommandEval {
		builder.WriteString("  PATH                Package checkout (default: project directory)\n")
		builder.WriteString("  --skill NAME        Select scenarios for one declared skill\n")
		builder.WriteString("  --runner AGENT      Preview claude-code, codex, cursor, antigravity, grok or copilot\n")
		builder.WriteString("  --repeats N         Plan 3, 4 or 5 repeats per scenario (default: 3)\n")
	}
	if command == CommandReview {
		fmt.Fprintf(&builder, "  PATH                Review one SKILL.md or skill directory (default: all project skills, up to %d)\n", MaxProjectReviewSkills)
		builder.WriteString("  --runner AGENT       Use claude-code (alias claude), codex, cursor, antigravity, grok or copilot.\n                      Omit for PATH lookup only. A bare agent is probed only with --runner cursor.\n")
		builder.WriteString("                      Cursor trusts the temporary workspace. ACR removes its trust marker.\n")
		builder.WriteString("                      Project reviews stop on runner failure and list unreviewed skills.\n                      If Copilot exhausts its monthly quota (HTTP 402), choose another --runner.\n")
		builder.WriteString("  --model NAME         Select a native model or alias (requires --runner). Omit to use the native default.\n")
		builder.WriteString("                      JSON omits the model if neither requested nor reported, as seen with Antigravity.\n")
	}
	if spec.allowDryRun {
		if command == CommandPublish {
			builder.WriteString("  --dry-run           Build the package and check the tag and release on GitHub. Nothing is uploaded.\n")
		} else {
			builder.WriteString("  --dry-run           Plan without applying changes\n")
		}
	}
	if spec.allowLockOnly {
		builder.WriteString("  --lock-only         Update dependency state and defer native output changes.\n")
		switch command {
		case CommandInstall:
			builder.WriteString("                      Local installs still authorize the source directory.\n")
		case CommandUninstall:
			builder.WriteString("                      Still revoke local authorization or delete the vendor tree.\n")
		}
	}
	if spec.allowTrack {
		builder.WriteString("  --track             Opt into committing realized files; never stage files automatically\n")
	}
	if spec.allowNonInteractive {
		builder.WriteString("  --non-interactive   Never prompt for input\n")
	}
	if spec.allowAgents {
		builder.WriteString("  --agent NAME        Select antigravity, claude-code, codex, cursor, grok, or copilot\n                      Repeat for multiple agents.\n                      Pass all alone for every detected agent\n")
	}
	if spec.allowAgents && command == CommandInit {
		builder.WriteString("                      Replaces the saved list. Name every agent to keep.\n")
	}
	if spec.command == CommandMigrate && !producer {
		builder.WriteString("  --freshness install  Resolve migrated Tessl versions as latest (consumer only)\n")
	} else if spec.allowFreshness {
		builder.WriteString("  --freshness POLICY  Use install, outdated, or none (default install)\n")
	}
	if spec.command == CommandInstall {
		builder.WriteString("  --if-missing        Preserve an existing request/hold and lock; resolve missing state only\n")
	}
	if spec.allowDowngrade {
		builder.WriteString("  --hold              Roll back a latest dependency temporarily behind a resume barrier\n")
		builder.WriteString("  --pin               Replace latest with a permanent pin\n")
	}
	if spec.allowPolicy {
		builder.WriteString("  --policy POLICY     Override agents.yaml with outdated, install, or none\n")
		builder.WriteString("    install           Install the declared dependencies and write agent files\n")
		builder.WriteString("    outdated          Report available updates without installing them\n")
		builder.WriteString("    none              Skip the session-start check\n")
	}
	if spec.allowRepository {
		builder.WriteString("  --repository URL    Target identity in --acr-only mode; otherwise fill omitted source.repository\n")
		builder.WriteString("  --acr-only          Convert the package and remove supported Tessl metadata. Requires --repository URL. Add --dry-run to preview changes.\n")
		builder.WriteString("  --package-version SEMVER  Override source version in --acr-only mode\n")
		builder.WriteString("  --conversion-input PATH   Apply reviewed, source-bound replacements in --acr-only mode\n")
	}
	if spec.allowMigration {
		builder.WriteString("  --mapping-file PATH Load Tessl-to-GitHub mappings from YAML\n")
		builder.WriteString("  --map FROM=SOURCE   Map one Tessl package; repeat for multiple packages\n")
		builder.WriteString("  --vendor-unmapped   Copy unmapped packages into .agents/vendor\n")
		builder.WriteString("  --finalize          Remove Tessl-owned output after safety checks\n")
		builder.WriteString("  --accept-reviewed-changes TOKEN  Finalize the reviewed differences a --finalize --dry-run preview listed under that token\n")
	}
	builder.WriteString("  -h, --help          Show command help\n")
	if command == CommandInstall {
		builder.WriteString("\nExample:\n  " + installPreview + "\n")
	}
	if command == CommandReview {
		builder.WriteString("\nEach score has a reason. The review lists ambiguities (conflicting instructions)\n")
		builder.WriteString("and highest_value_change (the most useful edit, or null).\n")
	}
	return builder.String()
}

// parseLocalPath classifies paths before @ is interpreted as a version separator.
func parseLocalPath(value string) (bool, string, error) {
	explicit := strings.HasPrefix(value, "file:")
	raw := strings.TrimPrefix(value, "file:")
	local := explicit || raw == "." || raw == ".." || strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") || strings.HasPrefix(raw, "/")
	if !local {
		return false, "", nil
	}
	if raw == "" || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\x00\r\n") {
		return true, "", usageError("local path must name a directory\nuse ./my-plugin or file:/absolute/path, not file://")
	}
	return true, path.Clean(raw), nil
}
