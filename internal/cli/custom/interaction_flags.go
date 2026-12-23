// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package custom

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/interactions"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
)

const maxPromptCacheKeyRunes = 64

// attachInteractionFlags adds ergonomic first-class flags to "generate"
// (--thinking-level, --search, --code-execution, --url-context,
// --response-schema, --prompt-cache-key, --max-output-tokens) and "agent run"
// (--environment, --system), merging them cleanly into the request body JSON
// before the existing input/generated handlers run.
func attachInteractionFlags(root *cobra.Command) error {
	genCmd := findChild(root, "generate")
	if genCmd == nil {
		return fmt.Errorf("expected generate command to attach flags to, but it is not registered")
	}
	if err := attachGenerateFlags(genCmd); err != nil {
		return fmt.Errorf("generate flags: %w", err)
	}

	agentGroup := findChild(root, "agent")
	if agentGroup == nil {
		return fmt.Errorf("expected the generated agent group to attach flags under")
	}
	agentRunCmd := findChild(agentGroup, "run")
	if agentRunCmd == nil {
		return fmt.Errorf("expected agent run command to attach flags to, but it is not registered")
	}
	if err := attachAgentRunFlags(agentRunCmd); err != nil {
		return fmt.Errorf("agent run flags: %w", err)
	}
	return nil
}

func attachGenerateFlags(cmd *cobra.Command) error {
	next := cmd.RunE
	if next == nil {
		return fmt.Errorf("command %q has no RunE", cmd.Name())
	}

	cmd.Flags().String("thinking-level", "", "Reasoning depth: minimal, low, medium, high, or xhigh")
	cmd.Flags().Bool("search", false, "Enable Google Search grounding")
	cmd.Flags().Bool("code-execution", false, "Enable server-side code execution tool")
	cmd.Flags().Bool("url-context", false, "Enable URL context tool")
	cmd.Flags().String("response-schema", "", "JSON Schema for structured JSON output (inline JSON or @file.json)")
	cmd.Flags().String("prompt-cache-key", "", "Prefix cache routing key (up to 64 Unicode characters)")
	cmd.Flags().Int("max-output-tokens", 0, "Maximum number of output tokens to generate")

	flagutil.MarkRequestInput(cmd,
		"thinking-level",
		"search",
		"code-execution",
		"url-context",
		"response-schema",
		"prompt-cache-key",
		"max-output-tokens",
	)
	usage.MarkDynamic(cmd)

	// Keep generate --help within the 40-line compact help budget.
	cmd.Long = "Send a prompt to a Gemini model and stream text deltas to stdout (--stream=false for one complete interaction; full request control: \"gemini-api agent run\").\nArguments: <prompt>  Prompt to send to the model"
	cmd.Example = "  gemini-api generate \"Explain concurrency in one sentence\""

	cmd.RunE = func(c *cobra.Command, args []string) error {
		if usageRequested(c) {
			return next(c, args)
		}
		if schema, _ := c.Flags().GetBool("schema"); schema {
			return next(c, args)
		}

		changed := flagutil.FlagChanged(c, "thinking-level") ||
			flagutil.FlagChanged(c, "search") ||
			flagutil.FlagChanged(c, "code-execution") ||
			flagutil.FlagChanged(c, "url-context") ||
			flagutil.FlagChanged(c, "response-schema") ||
			flagutil.FlagChanged(c, "prompt-cache-key") ||
			flagutil.FlagChanged(c, "max-output-tokens")
		if !changed {
			return next(c, args)
		}

		if err := mergeGenerateFlagsIntoBody(c); err != nil {
			return err
		}
		return next(c, args)
	}
	return nil
}

func mergeGenerateFlagsIntoBody(c *cobra.Command) error {
	stdinClaimed, _ := flagutil.GetBoolFlag(c, "stdin")

	// Validate inputs before touching stdin or --body.
	var thinkingLevel string
	if flagutil.FlagChanged(c, "thinking-level") {
		raw, _ := flagutil.GetStringFlag(c, "thinking-level")
		thinkingLevel = strings.ToLower(strings.TrimSpace(raw))
		tl := interactions.ThinkingLevel(thinkingLevel)
		if !tl.IsExact() {
			return usageError(fmt.Sprintf("invalid --thinking-level %q; valid values: minimal, low, medium, high, xhigh", raw))
		}
	}

	var maxOutputTokens int
	hasMaxTokens := flagutil.FlagChanged(c, "max-output-tokens")
	if hasMaxTokens {
		v, err := c.Flags().GetInt("max-output-tokens")
		if err != nil {
			return usageError(fmt.Sprintf("invalid --max-output-tokens: %v", err))
		}
		if v <= 0 {
			return usageError("--max-output-tokens must be greater than 0")
		}
		maxOutputTokens = v
	}

	var cacheKey string
	hasCacheKey := flagutil.FlagChanged(c, "prompt-cache-key")
	if hasCacheKey {
		raw, _ := flagutil.GetStringFlag(c, "prompt-cache-key")
		cacheKey = strings.TrimSpace(raw)
		if cacheKey == "" {
			return usageError("--prompt-cache-key cannot be empty")
		}
		if utf8.RuneCountInString(cacheKey) > maxPromptCacheKeyRunes {
			return usageError(fmt.Sprintf("--prompt-cache-key exceeds %d Unicode characters", maxPromptCacheKeyRunes))
		}
	}

	var responseSchema map[string]any
	if flagutil.FlagChanged(c, "response-schema") {
		raw, _ := flagutil.GetStringFlag(c, "response-schema")
		if strings.TrimSpace(raw) == "@-" && stdinClaimed {
			return usageError("--stdin and --response-schema @- both read stdin")
		}
		if strings.TrimSpace(raw) == "@-" && flagutil.FlagChanged(c, "body") {
			if bodyVal, _ := c.Flags().GetString("body"); strings.TrimSpace(bodyVal) == "@-" {
				return usageError("--body @- and --response-schema @- both read stdin")
			}
		}
		parsed, err := parseJSONObjectArg(c, "--response-schema", raw)
		if err != nil {
			return err
		}
		responseSchema = parsed
	}

	var toolTypes []string
	if v, _ := flagutil.GetBoolFlag(c, "search"); v {
		toolTypes = append(toolTypes, string(interactions.ToolTypeGoogleSearch))
	}
	if v, _ := flagutil.GetBoolFlag(c, "code-execution"); v {
		toolTypes = append(toolTypes, string(interactions.ToolTypeCodeExecution))
	}
	if v, _ := flagutil.GetBoolFlag(c, "url-context"); v {
		toolTypes = append(toolTypes, string(interactions.ToolTypeURLContext))
	}

	bodyMap, bodyFlag, err := loadOrInitBodyMap(c, stdinClaimed)
	if err != nil {
		return err
	}

	if thinkingLevel != "" || hasMaxTokens {
		genCfg, err := ensureNestedObject(bodyMap, "generation_config")
		if err != nil {
			return err
		}
		if thinkingLevel != "" {
			if _, exists := genCfg["thinking_level"]; exists {
				return usageError("duplicate key: --thinking-level conflicts with generation_config.thinking_level in --body")
			}
			genCfg["thinking_level"] = thinkingLevel
		}
		if hasMaxTokens {
			if _, exists := genCfg["max_output_tokens"]; exists {
				return usageError("duplicate key: --max-output-tokens conflicts with generation_config.max_output_tokens in --body")
			}
			genCfg["max_output_tokens"] = maxOutputTokens
		}
		bodyMap["generation_config"] = genCfg
	}

	if len(toolTypes) > 0 {
		tools, err := ensureObjectSlice(bodyMap, "tools")
		if err != nil {
			return err
		}
		for _, tt := range toolTypes {
			if hasToolType(tools, tt) {
				continue
			}
			tools = append(tools, map[string]any{"type": tt})
		}
		bodyMap["tools"] = tools
	}

	if responseSchema != nil {
		if _, exists := bodyMap["response_format"]; exists {
			return usageError("duplicate key: --response-schema conflicts with response_format in --body")
		}
		bodyMap["response_format"] = map[string]any{
			"type":      "text",
			"mime_type": "application/json",
			"schema":    responseSchema,
		}
	}

	if hasCacheKey {
		if _, exists := bodyMap["prompt_cache_key"]; exists {
			return usageError("duplicate key: --prompt-cache-key conflicts with prompt_cache_key in --body")
		}
		bodyMap["prompt_cache_key"] = cacheKey
	}

	return storeBodyMap(c, bodyFlag, bodyMap)
}

func attachAgentRunFlags(cmd *cobra.Command) error {
	next := cmd.RunE
	if next == nil {
		return fmt.Errorf("command %q has no RunE", cmd.Name())
	}

	cmd.Flags().String("environment", "", `Sandbox environment ("remote", "<env_id>", inline JSON, or @file.json)`)
	cmd.Flags().String("system", "", "System instruction to steer a model run (model variant only)")
	_ = cmd.Flags().SetAnnotation("system", "speakeasy:group", []string{"Model variant"})
	_ = cmd.Flags().SetAnnotation("system", "speakeasy:group-order", []string{"1"})

	flagutil.MarkRequestInput(cmd, "environment", "system")
	usage.MarkDynamic(cmd)

	// Keep agent run --help within the 40-line compact help budget.
	cmd.Example = "  gemini-api agent run \"Analyze market trends for Q3\" --agent deep-research-preview-04-2026\n" +
		"  gemini-api agent run \"Explain concurrency vs parallelism\" --model gemini-4-neon"

	cmd.RunE = func(c *cobra.Command, args []string) error {
		if usageRequested(c) {
			return next(c, args)
		}
		if schema, _ := c.Flags().GetBool("schema"); schema {
			return next(c, args)
		}

		envChanged := flagutil.FlagChanged(c, "environment")
		sysChanged := flagutil.FlagChanged(c, "system")
		if !envChanged && !sysChanged {
			return next(c, args)
		}

		if err := mergeAgentRunFlagsIntoBody(c, envChanged, sysChanged); err != nil {
			return err
		}
		return next(c, args)
	}
	return nil
}

func mergeAgentRunFlagsIntoBody(c *cobra.Command, envChanged, sysChanged bool) error {
	var envVal any
	if envChanged {
		raw, _ := flagutil.GetStringFlag(c, "environment")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return usageError("--environment cannot be empty")
		}
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "@") {
			if trimmed == "@-" && flagutil.FlagChanged(c, "body") {
				if bodyVal, _ := c.Flags().GetString("body"); strings.TrimSpace(bodyVal) == "@-" {
					return usageError("--body @- and --environment @- both read stdin")
				}
			}
			parsed, err := parseJSONObjectArg(c, "--environment", trimmed)
			if err != nil {
				return err
			}
			envVal = parsed
		} else {
			envVal = trimmed
		}
	}

	var sysVal string
	if sysChanged {
		if flagutil.FlagChanged(c, "agent") {
			return usageError("cannot combine --system with --agent",
				"Configure system instructions on a managed agent with \"gemini-api agent create\" or \"gemini-api agent update\"")
		}
		raw, _ := flagutil.GetStringFlag(c, "system")
		sysVal = strings.TrimSpace(raw)
		if sysVal == "" {
			return usageError("--system cannot be empty")
		}
	}

	bodyMap, bodyFlag, err := loadOrInitBodyMap(c, false)
	if err != nil {
		return err
	}

	if sysChanged {
		if _, hasAgent := bodyMap["agent"]; hasAgent {
			return usageError("cannot combine --system with \"agent\" in --body",
				"Configure system instructions on a managed agent with \"gemini-api agent create\" or \"gemini-api agent update\"")
		}
		if _, exists := bodyMap["system_instruction"]; exists {
			return usageError("duplicate key: --system conflicts with system_instruction in --body")
		}
		bodyMap["system_instruction"] = sysVal
	}

	if envChanged {
		if _, exists := bodyMap["environment"]; exists {
			return usageError("duplicate key: --environment conflicts with environment in --body")
		}
		bodyMap["environment"] = envVal
	}

	return storeBodyMap(c, bodyFlag, bodyMap)
}

func loadOrInitBodyMap(c *cobra.Command, stdinClaimed bool) (map[string]any, string, error) {
	bodyFlag := "body"
	if c.Flags().Lookup("body-param") != nil && flagutil.FlagChanged(c, "body-param") {
		if flagutil.FlagChanged(c, "body") {
			return nil, "", usageError("cannot combine --body and --body-param")
		}
		bodyFlag = "body-param"
	}

	hasExplicitBody := flagutil.FlagChanged(c, bodyFlag)
	if hasExplicitBody {
		if stdinClaimed {
			if v, _ := c.Flags().GetString(bodyFlag); strings.TrimSpace(v) == "@-" {
				return nil, "", usageError("--stdin and --" + bodyFlag + " @- both read stdin; pass the body from a file (@path) or inline instead")
			}
		}
		if err := flagutil.ResolveBodyFlag(c, bodyFlag); err != nil {
			return nil, "", output.CLIError(c, err)
		}
		raw, _ := c.Flags().GetString(bodyFlag)
		if strings.TrimSpace(raw) == "" {
			return map[string]any{}, bodyFlag, nil
		}
		var m map[string]any
		if err := decodeBodyJSON([]byte(raw), &m); err != nil || m == nil {
			return nil, "", usageError(fmt.Sprintf("invalid JSON in --%s: %v", bodyFlag, err))
		}
		return m, bodyFlag, nil
	}

	if !stdinClaimed {
		attached, err := flagutil.AttachStdinBody(c, "body")
		if err != nil {
			return nil, "", output.CLIError(c, err)
		}
		if attached {
			raw, err := io.ReadAll(c.InOrStdin())
			if err != nil {
				return nil, "", usageError(fmt.Sprintf("cannot read stdin: %v", err))
			}
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) > 0 {
				var m map[string]any
				if err := decodeBodyJSON(trimmed, &m); err != nil || m == nil {
					if c.Flags().Lookup("stdin") != nil {
						return nil, "", usageError(fmt.Sprintf("failed to parse stdin as JSON: %v", err),
							"Piped stdin is read as the JSON request body; add --stdin to send it as prompt text instead")
					}
					return nil, "", usageError(fmt.Sprintf("failed to parse stdin as JSON: %v", err))
				}
				return m, bodyFlag, nil
			}
		}
	}

	return map[string]any{}, bodyFlag, nil
}

func storeBodyMap(c *cobra.Command, bodyFlag string, bodyMap map[string]any) error {
	encoded, err := json.Marshal(bodyMap)
	if err != nil {
		return output.CLIError(c, err)
	}
	if err := c.Flags().Set(bodyFlag, string(encoded)); err != nil {
		return output.CLIError(c, err)
	}
	return nil
}

func parseJSONObjectArg(c *cobra.Command, flagLabel, raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, usageError(flagLabel + " cannot be empty")
	}
	var data []byte
	switch {
	case trimmed == "@-":
		var err error
		data, err = io.ReadAll(c.InOrStdin())
		if err != nil {
			return nil, usageError(fmt.Sprintf("%s: cannot read stdin: %v", flagLabel, err))
		}
	case strings.HasPrefix(trimmed, "@"):
		path := strings.TrimSpace(strings.TrimPrefix(trimmed, "@"))
		if path == "" {
			return nil, usageError(flagLabel + ": missing file path after '@'")
		}
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, usageError(fmt.Sprintf("%s: cannot read %q: %v", flagLabel, path, err))
		}
	default:
		data = []byte(trimmed)
	}

	var parsed map[string]any
	if err := decodeBodyJSON(data, &parsed); err != nil || parsed == nil {
		if err == nil {
			return nil, usageError(flagLabel + " must be a JSON object")
		}
		return nil, usageError(fmt.Sprintf("%s: invalid JSON object: %v", flagLabel, err))
	}
	return parsed, nil
}

func ensureNestedObject(parent map[string]any, key string) (map[string]any, error) {
	existing, ok := parent[key]
	if !ok || existing == nil {
		return map[string]any{}, nil
	}
	m, ok := existing.(map[string]any)
	if !ok {
		return nil, usageError(fmt.Sprintf("%s in --body must be a JSON object", key))
	}
	return m, nil
}

func ensureObjectSlice(parent map[string]any, key string) ([]any, error) {
	existing, ok := parent[key]
	if !ok || existing == nil {
		return nil, nil
	}
	s, ok := existing.([]any)
	if !ok {
		return nil, usageError(fmt.Sprintf("%s in --body must be a JSON array", key))
	}
	return s, nil
}

func hasToolType(tools []any, toolType string) bool {
	for _, entry := range tools {
		if m, ok := entry.(map[string]any); ok {
			if t, ok := m["type"].(string); ok && t == toolType {
				return true
			}
		}
	}
	return false
}
