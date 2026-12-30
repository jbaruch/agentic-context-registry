//go:build darwin || linux

package eval

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/grok"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

const grokModel = "grok-4.7"

// Grok 1.0.122 advertises these tools even with an empty --tools list.
// readGrok rejects any judge inventory left after exclusion.
const grokJudgeExcluded = "run_terminal_command,read_file,search_replace,list_dir,grep,kill_command_or_subagent," +
	"todo_write,get_command_or_subagent_output,scheduler_create,scheduler_delete,scheduler_list,monitor," +
	"search_tool,use_tool,workflow,enter_plan_mode,exit_plan_mode,ask_user_question,send_feedback," +
	"image_gen,image_edit,image_to_video,reference_to_video,write"

func prepareGrok(ctx context.Context, executable, dir string, rev revision, report *runReport) (runner, []cli.Notice, error) {
	target := grok.New()
	prefix := ""
	target.GitPrefix = &prefix
	if err := rev.install(ctx, dir, target); err != nil {
		return nil, nil, err
	}
	skills := map[string]string{}
	for _, s := range rev.pkg.Artifacts.Skills {
		if rev.skill != "" && s.ID != rev.skill {
			continue
		}
		name, err := adapter.NativeArtifactName("github:"+rev.pkg.Name, s.ID)
		if err != nil {
			return nil, nil, err
		}
		body, err := os.ReadFile(filepath.Join(dir, grok.SkillsRoot, name, "SKILL.md"))
		if err != nil {
			return nil, nil, err
		}
		meta, _, err := adapter.ParseFrontmatter(body, "package skill")
		if err != nil {
			return nil, nil, err
		}
		if visible, set := meta["user-invocable"]; set && fmt.Sprint(visible) != "true" {
			if slices.ContainsFunc(rev.scenarios, func(sc scenario) bool { return sc.Skill != nil && *sc.Skill == s.ID }) {
				return nil, nil, failure("eval_runner_unavailable", "Grok hides skill %s. Set user-invocable to true to evaluate its activation.", s.ID)
			}
			continue
		}
		alias, _ := meta["name"].(string)
		for _, key := range []string{name, alias} {
			if key == "" {
				continue
			}
			if old := skills[key]; old != "" && old != s.ID {
				return nil, nil, failure("eval_runner_unavailable", "Give each Grok skill a distinct name and retry.")
			}
			skills[key] = s.ID
		}
	}
	version, err := evalVersion(ctx, executable, dir, "grok")
	if err != nil {
		return nil, nil, err
	}
	report.AgentVersion = version
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		args := []string{"--model", grokModel, "--output-format", "streaming-messages-json", "--permission-mode", "dontAsk",
			"--sandbox", "off", "--no-memory", "--no-subagents", "--disable-web-search", "--verbatim",
			"--deny", "Bash", "--deny", "Edit", "--deny", "Write", "--deny", "MCPTool"}
		if in.role == judge {
			args = append(args, "--disallowed-tools", grokJudgeExcluded, "--max-turns", "1")
		} else {
			args = append(args, "--disallowed-tools", "search_tool,use_tool", "--trust", "--tools", "read_file,grep,list_dir,skill", "--max-turns", "10")
		}
		env := []string{"GROK_HOME=" + filepath.Join(in.dir, ".tmp", ".grok"), "XAI_API_KEY=" + os.Getenv("XAI_API_KEY")}
		for _, host := range []string{"CURSOR", "CLAUDE"} {
			for _, source := range []string{"RULES", "SKILLS", "MCPS", "HOOKS", "AGENTS"} {
				env = append(env, "GROK_"+host+"_"+source+"_ENABLED=0")
			}
		}
		return runIsolated(ctx, executable, in, append(args, "-p"), env, func(r io.Reader) (invocationResult, error) {
			return readGrok(r, skills, in)
		})
	}
	return run, []cli.Notice{{Code: "eval_activation_unverified", Message: "Check Grok project trust and skill discovery on this CLI version."}}, nil
}

func readGrok(r io.Reader, skills map[string]string, in invocation) (invocationResult, error) {
	invalid := errors.New("invalid Grok message stream; check grok help and --output-format streaming-messages-json")
	lines := agentexec.NewStream(r, invalid)
	out := invocationResult{activated: []string{}}
	pending := map[string]string{}
	models := agentexec.Models{}
	var init, done bool
	for lines.Scan() {
		var e struct {
			Type    string           `json:"type"`
			Subtype string           `json:"subtype"`
			Model   string           `json:"model"`
			Tools   []string         `json:"tools"`
			Servers []jsontext.Value `json:"mcp_servers"`
			Skills  []string         `json:"skills"`
			Result  *string          `json:"result"`
			Failed  *bool            `json:"is_error"`
			Stop    string           `json:"stop_reason"`
			Message jsontext.Value   `json:"message"`
			Errors  []string         `json:"errors"`
		}
		if json.Unmarshal(lines.Bytes(), &e) != nil {
			return invocationResult{}, fmt.Errorf("%w: %s", invalid, agentexec.CleanDiagnostic(lines.Text()))
		}
		if done {
			return invocationResult{}, invalid
		}
		switch e.Type {
		case "assistant", "user":
			var message struct {
				Model   string `json:"model"`
				Content []struct {
					Type  string `json:"type"`
					Name  string `json:"name"`
					ID    string `json:"id"`
					Input struct {
						Skill string `json:"skill"`
						Name  string `json:"name"`
						Path  string `json:"path"`
					} `json:"input"`
					Call   string `json:"tool_use_id"`
					Failed bool   `json:"is_error"`
				} `json:"content"`
			}
			if !init || json.Unmarshal(e.Message, &message) != nil || message.Content == nil {
				return invocationResult{}, invalid
			}
			if e.Type == "assistant" {
				models[message.Model] = true
			}
			for _, b := range message.Content {
				switch b.Type {
				case "text", "thinking", "redacted_thinking":
				case "tool_use":
					if in.role == judge || e.Type != "assistant" || b.ID == "" {
						return invocationResult{}, errRunnerPolicy
					}
					switch b.Name {
					case "read_file", "Read":
						if !in.treatment {
							continue
						}
						for name, id := range skills {
							if filepath.Clean(strings.TrimPrefix(b.Input.Path, in.dir+"/")) == filepath.Join(grok.SkillsRoot, name, "SKILL.md") {
								pending[b.ID] = id
							}
						}
					case "Grep", "Glob", "grep", "glob", "list_dir":
					case "Skill", "skill", "use_skill":
						id := skills[b.Input.Skill]
						if id == "" {
							id = skills[b.Input.Name]
						}
						if id == "" || !in.treatment {
							return invocationResult{}, errRunnerPolicy
						}
						pending[b.ID] = id
					default:
						return invocationResult{}, fmt.Errorf("%w: unexpected Grok tool; check permissions", errRunnerPolicy)
					}
				case "tool_result":
					if in.role == judge || e.Type != "user" {
						return invocationResult{}, errRunnerPolicy
					}
					if id := pending[b.Call]; id != "" && !b.Failed && !slices.Contains(out.activated, id) {
						out.activated = append(out.activated, id)
					}
					delete(pending, b.Call)
				default:
					return invocationResult{}, invalid
				}
			}
		case "system":
			if init || e.Subtype != "init" || e.Tools == nil || e.Skills == nil || e.Servers == nil || len(e.Servers) != 0 || in.role == judge && len(e.Tools) > 0 {
				return invocationResult{}, fmt.Errorf("%w: check Grok tool and MCP settings", errRunnerPolicy)
			}
			if e.Model != "" && e.Model != "unknown" && e.Model != grokModel {
				return invocationResult{}, fmt.Errorf("%w: check access to %s", errRunnerPolicy, grokModel)
			}
			seen := map[string]bool{}
			if in.role == solve {
				if len(e.Tools) == 0 {
					return invocationResult{}, fmt.Errorf("%w: Grok exposed no solve tools; check --tools", errRunnerPolicy)
				}
				for _, tool := range e.Tools {
					switch tool {
					case "Read", "Glob", "Grep", "Skill", "read_file", "list_dir", "glob", "grep", "skill", "use_skill":
					default:
						return invocationResult{}, fmt.Errorf("%w: unexpected Grok tool inventory; check --tools", errRunnerPolicy)
					}
				}
			}
			for _, name := range e.Skills {
				if !in.treatment || skills[name] == "" {
					return invocationResult{}, fmt.Errorf("%w: unexpected Grok skill; check discovery settings", errRunnerPolicy)
				}
				seen[skills[name]] = true
			}
			for _, id := range skills {
				if in.treatment && !seen[id] {
					return invocationResult{}, fmt.Errorf("%w: Grok missed a package skill; check project trust", errRunnerPolicy)
				}
			}
			init = true
		case "result":
			if e.Subtype != "success" || e.Failed == nil || *e.Failed || len(e.Errors) > 0 {
				if e.Result != nil {
					e.Errors = append(e.Errors, *e.Result)
				}
				if len(e.Errors) == 0 && len(e.Message) > 0 {
					e.Errors = append(e.Errors, e.Message.String())
				}
				return invocationResult{}, agentexec.NativeFailure("grok", e.Subtype, strings.Join(e.Errors, " "))
			}
			if !init || e.Result == nil || len(*e.Result) > maxFileBytes || e.Stop != "" && e.Stop != "end_turn" {
				return invocationResult{}, invalid
			}
			if len(pending) > 0 {
				return invocationResult{}, errors.New("incomplete Grok skill evidence; check tool results")
			}
			out.answer = *e.Result
			done = true
		case "error", "retry":
			return invocationResult{}, agentexec.NativeFailure("grok", e.Type, lines.Text())
		default:
			return invocationResult{}, fmt.Errorf("%w: %s", invalid, agentexec.CleanDiagnostic(lines.Text()))
		}
	}
	if err := lines.Err(); err != nil {
		return invocationResult{}, err
	}
	if !done {
		return invocationResult{}, io.ErrUnexpectedEOF
	}
	out.model = models.Single("")
	if out.model != grokModel {
		return invocationResult{}, fmt.Errorf("%w: Grok did not confirm %s; check model access", errRunnerPolicy, grokModel)
	}
	return out, nil
}
