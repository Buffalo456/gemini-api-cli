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
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google-gemini/gemini-api-cli/internal/client"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/interactions"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/operations"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
)

const (
	defaultAgentStatusWaitTimeout  = 10 * time.Minute
	defaultAgentStatusPollInterval = 2 * time.Second
)

// attachAgentStatusPorcelain extends the generated "agent status" command with
// --wait (polling until a terminal state) and --text (extracting the final
// assistant text without requiring a custom --jq expression).
func attachAgentStatusPorcelain(root *cobra.Command) error {
	agentGroup := findChild(root, "agent")
	if agentGroup == nil {
		return fmt.Errorf("expected the generated agent group to mount status porcelain under")
	}
	cmd := findChild(agentGroup, "status")
	if cmd == nil {
		return fmt.Errorf("expected agent status command to attach porcelain to, but it is not registered")
	}
	original := cmd.RunE
	if original == nil {
		return fmt.Errorf("agent status command has no RunE")
	}

	cmd.Flags().Bool("wait", false, "Poll until the interaction reaches a terminal state (incompatible with --stream)")
	cmd.Flags().Duration("wait-timeout", defaultAgentStatusWaitTimeout, "Maximum time to wait when --wait is set")
	cmd.Flags().Lookup("wait-timeout").DefValue = "10m"
	cmd.Flags().Duration("poll-interval", defaultAgentStatusPollInterval, "Polling interval when --wait is set")
	cmd.Flags().Lookup("poll-interval").DefValue = "2s"
	cmd.Flags().Bool("text", false, "Print only the final model text output (incompatible with --stream)")

	usage.MarkDynamic(cmd)

	cmd.RunE = func(c *cobra.Command, args []string) error {
		if usageRequested(c) {
			return original(c, args)
		}

		waitFlag, _ := flagutil.GetBoolFlag(c, "wait")
		textFlag, _ := flagutil.GetBoolFlag(c, "text")
		waitTimeoutChanged := flagutil.FlagChanged(c, "wait-timeout")
		pollIntervalChanged := flagutil.FlagChanged(c, "poll-interval")

		if !waitFlag && !textFlag {
			if waitTimeoutChanged || pollIntervalChanged {
				return usageError("--wait-timeout and --poll-interval require --wait")
			}
			return original(c, args)
		}

		if !waitFlag && (waitTimeoutChanged || pollIntervalChanged) {
			return usageError("--wait-timeout and --poll-interval require --wait")
		}

		streamFlag, _ := flagutil.GetBoolFlag(c, "stream")
		if streamFlag {
			if waitFlag {
				return usageError("cannot combine --wait with --stream")
			}
			return usageError("cannot combine --text with --stream",
				"Use --stream alone to stream text deltas as they arrive")
		}
		if flagutil.FlagChanged(c, "last-event-id") {
			if waitFlag {
				return usageError("cannot combine --wait with --last-event-id")
			}
			return usageError("cannot combine --text with --last-event-id")
		}

		waitTimeout, err := c.Flags().GetDuration("wait-timeout")
		if err != nil {
			return usageError(fmt.Sprintf("invalid --wait-timeout: %v", err))
		}
		pollInterval, err := c.Flags().GetDuration("poll-interval")
		if err != nil {
			return usageError(fmt.Sprintf("invalid --poll-interval: %v", err))
		}
		if waitFlag {
			if waitTimeout <= 0 {
				return usageError("--wait-timeout must be greater than 0")
			}
			if pollInterval <= 0 {
				return usageError("--poll-interval must be greater than 0")
			}
		}

		if err := flagutil.ResolvePositionalFlag(c, args); err != nil {
			return err
		}
		id, _ := flagutil.GetStringFlag(c, "id")
		id = strings.TrimSpace(id)
		if id == "" {
			return output.UsageHelpError(c, errors.New("missing required flag --id (or pass the interaction ID as [id])"))
		}
		if id == "." || id == ".." {
			return usageError(`Resource IDs cannot be "." or "..".`)
		}

		req := operations.GetInteractionByIDRequest{
			ID:     id,
			Stream: boolPtr(false),
		}
		if includeInput, changed := flagutil.GetBoolFlag(c, "include-input"); changed {
			req.IncludeInput = boolPtr(includeInput)
		}

		s, err := client.NewClient(c)
		if err != nil {
			return err
		}
		opts, err := callOpts(c)
		if err != nil {
			return err
		}

		if isDryRun(c) {
			if _, err := s.Agent.Status(c.Context(), req, opts...); err != nil {
				return output.Error(c, err)
			}
			return nil
		}

		ctx := c.Context()
		var cancel context.CancelFunc
		if waitFlag {
			ctx, cancel = context.WithTimeout(ctx, waitTimeout)
			defer cancel()
		}

		var res *operations.GetInteractionByIDResponse
		for {
			stopProgress := output.StartRequestProgress(c)
			res, err = s.Agent.Status(ctx, req, opts...)
			stopProgress()
			if err != nil {
				if waitFlag && errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return runtimeError(fmt.Sprintf("timed out after %s waiting for interaction %s to complete", waitTimeout, id))
				}
				return output.Error(c, err)
			}
			if res == nil || res.Interaction == nil {
				return runtimeError("empty response from the API")
			}
			if !waitFlag || !isInteractionPending(res.Interaction.Status) {
				break
			}
			progress(c, "Interaction %s: %s...", id, res.Interaction.Status)
			if err := sleepWithContext(ctx, pollInterval); err != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return runtimeError(fmt.Sprintf("timed out after %s waiting for interaction %s to complete (last status: %s)", waitTimeout, id, res.Interaction.Status))
				}
				return output.Error(c, err)
			}
		}

		if textFlag {
			text, err := interactionText(res.Interaction)
			if err != nil {
				return err
			}
			text = strings.TrimRight(text, "\n")
			envelope := map[string]any{
				"id":     id,
				"status": string(res.Interaction.Status),
				"text":   text,
			}
			if res.Interaction.ID != nil && *res.Interaction.ID != "" {
				envelope["id"] = *res.Interaction.ID
			}
			if u := usageEnvelope(res.Interaction.Usage); u != nil {
				envelope["usage"] = u
			}
			return emitResult(c, text, envelope)
		}

		return output.Result(c, res)
	}

	return nil
}

func isInteractionPending(status interactions.InteractionStatus) bool {
	return status == interactions.InteractionStatusQueued || status == interactions.InteractionStatusInProgress
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
