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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/google-gemini/gemini-api-cli/internal/config"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
)

const (
	defaultProfileName = "default"
	profileEnvVar      = "GEMINI_PROFILE"
	activeProfileFile  = "active_profile"
)

var profileNameShape = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// attachProfileSupport registers the global --profile flag (backed by
// GEMINI_PROFILE and ~/.config/gemini-api/active_profile), switches config and
// OS keychain namespaces in PersistentPreRunE, and mounts the "profile"
// management subcommand under the Manage group.
func attachProfileSupport(root *cobra.Command) error {
	if root.PersistentFlags().Lookup("profile") == nil {
		root.PersistentFlags().String("profile", "", "Named configuration profile to use (env: GEMINI_PROFILE; \"default\" uses the root config)")
		_ = root.PersistentFlags().SetAnnotation("profile", "speakeasy:group", []string{"Authentication"})
	}

	if findChild(root, "profile") == nil {
		profileCmd := newProfileCmd()
		profileCmd.GroupID = "manage"
		usage.MarkDynamic(profileCmd)
		root.AddCommand(profileCmd)
	}

	original := root.PersistentPreRunE
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if cmd == root {
			if hg, err := cmd.Flags().GetBool("help-global"); err == nil && hg {
				if original != nil {
					return original(cmd, args)
				}
				return nil
			}
		}
		if usageRequested(cmd) {
			if original != nil {
				return original(cmd, args)
			}
			return nil
		}

		profile, _, err := resolveActiveProfile(cmd)
		if err != nil {
			return err
		}

		if profile != "" && profile != defaultProfileName {
			config.Reset()
			if initErr := config.Init(profileCLIName(profile), "GEMINI"); initErr != nil {
				if !config.RunsWithoutConfig(cmd) {
					return initErr
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %v\n", initErr)
			}
		} else if isProfileConfigActive() {
			config.Reset()
		}

		if original != nil {
			return original(cmd, args)
		}
		return nil
	}

	return nil
}

func validateProfileName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", usageError("profile name cannot be empty")
	}
	if !profileNameShape.MatchString(trimmed) || trimmed == "." || trimmed == ".." {
		return "", usageError(fmt.Sprintf("invalid profile name %q; use 1-64 letters, digits, '.', '_', or '-' starting with a letter or digit", name))
	}
	return trimmed, nil
}

func profileCLIName(name string) string {
	if name == "" || name == defaultProfileName {
		return "gemini-api"
	}
	return filepath.Join("gemini-api", "profiles", name)
}

func isProfileConfigActive() bool {
	p := config.GetConfigPath()
	return strings.Contains(filepath.ToSlash(p), "/gemini-api/profiles/")
}

func profileBaseDir() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(homeDir, ".config", "gemini-api"), nil
}

func profileConfigPath(name string) string {
	base, err := profileBaseDir()
	if err != nil {
		return ""
	}
	if name == "" || name == defaultProfileName {
		return filepath.Join(base, "config.yaml")
	}
	return filepath.Join(base, "profiles", name, "config.yaml")
}

func readActiveProfileFile() (string, error) {
	base, err := profileBaseDir()
	if err != nil {
		return "", nil
	}
	data, err := os.ReadFile(filepath.Join(base, activeProfileFile))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	name := strings.TrimSpace(string(data))
	if name == "" || name == defaultProfileName {
		return "", nil
	}
	return validateProfileName(name)
}

// resolveActiveProfile resolves the profile name and its source ("flag", "env",
// "active_profile", or "default").
func resolveActiveProfile(cmd *cobra.Command) (name, source string, err error) {
	if cmd != nil && flagutil.FlagChanged(cmd, "profile") {
		raw, _ := flagutil.GetStringFlag(cmd, "profile")
		valid, err := validateProfileName(raw)
		if err != nil {
			return "", "", err
		}
		return valid, "flag", nil
	}
	if envVal := strings.TrimSpace(os.Getenv(profileEnvVar)); envVal != "" {
		valid, err := validateProfileName(envVal)
		if err != nil {
			return "", "", err
		}
		return valid, "env", nil
	}
	stored, err := readActiveProfileFile()
	if err != nil {
		return "", "", err
	}
	if stored != "" {
		return stored, "active_profile", nil
	}
	return defaultProfileName, "default", nil
}

func newProfileCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Switch and manage named configuration profiles",
		Long: "Manage named configuration and credential profiles.\n\n" +
			"Each profile stores its own config file under ~/.config/gemini-api/profiles/<name>/config.yaml\n" +
			"and its own OS keychain namespace, letting you switch between Free Tier, Paid Tier,\n" +
			"or separate projects without colliding credentials.\n\n" +
			"Override per command with --profile <name> or GEMINI_PROFILE=<name>.",
		Annotations: map[string]string{
			config.OptionalAnnotation:    "true",
			"speakeasy_settings_command": "true",
		},
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if usageRequested(cmd) {
				return emitUsageKDL(cmd, cmd.OutOrStdout())
			}
			return cmd.Help()
		},
	}

	cmd.AddCommand(
		newProfileCurrentCmd(),
		newProfileListCmd(),
		newProfileUseCmd(),
		newProfileDeleteCmd(),
	)
	return cmd
}

func newProfileCurrentCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "current",
		Short: "Show the active profile name and config path",
		Example: "  gemini-api profile current\n" +
			"  gemini-api profile current -o json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if usageRequested(cmd) {
				return emitUsageKDL(cmd, cmd.OutOrStdout())
			}
			name, source, err := resolveActiveProfile(cmd)
			if err != nil {
				return err
			}
			cfgPath := profileConfigPath(name)
			if output.IsMachineMode(cmd) || wantsEnvelope(cmd) {
				return output.LocalResult(cmd, map[string]any{
					"profile":     name,
					"source":      source,
					"config_file": cfgPath,
				})
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), name)
			return err
		},
	}
}

func newProfileListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List available profiles and mark the active one",
		Example: "  gemini-api profile list\n" +
			"  gemini-api profile list -o json",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if usageRequested(cmd) {
				return emitUsageKDL(cmd, cmd.OutOrStdout())
			}
			active, source, err := resolveActiveProfile(cmd)
			if err != nil {
				return err
			}
			names, err := listProfileNames()
			if err != nil {
				return output.Error(cmd, err)
			}
			if active != defaultProfileName {
				found := false
				for _, n := range names {
					if n == active {
						found = true
						break
					}
				}
				if !found {
					names = append(names, active)
					sort.Strings(names[1:])
				}
			}

			entries := make([]map[string]any, 0, len(names))
			for _, n := range names {
				entries = append(entries, map[string]any{
					"name":        n,
					"active":      n == active,
					"config_file": profileConfigPath(n),
				})
			}
			if output.IsMachineMode(cmd) || wantsEnvelope(cmd) {
				return output.LocalResult(cmd, map[string]any{
					"active":   active,
					"source":   source,
					"profiles": entries,
				})
			}
			out := cmd.OutOrStdout()
			for _, n := range names {
				marker := " "
				if n == active {
					marker = "*"
				}
				fmt.Fprintf(out, "%s %s\n", marker, n)
			}
			return nil
		},
	}
}

func newProfileUseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "use <name>",
		Short: "Set the default active profile (use \"default\" to reset)",
		Example: "  gemini-api profile use work\n" +
			"  gemini-api profile use default",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if usageRequested(cmd) {
				return emitUsageKDL(cmd, cmd.OutOrStdout())
			}
			if len(args) == 0 {
				return output.UsageHelpError(cmd, errors.New("missing required argument <name>"))
			}
			name, err := validateProfileName(args[0])
			if err != nil {
				return err
			}
			base, err := profileBaseDir()
			if err != nil {
				return output.Error(cmd, err)
			}
			activePath := filepath.Join(base, activeProfileFile)
			cfgPath := profileConfigPath(name)

			if isDryRun(cmd) {
				if output.IsMachineMode(cmd) || wantsEnvelope(cmd) {
					return output.LocalResult(cmd, map[string]any{
						"dry_run":     true,
						"local":       true,
						"profile":     name,
						"config_file": cfgPath,
					})
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "[DRY-RUN] profile use would switch active profile to %q (%s); no files modified\n", name, cfgPath)
				return nil
			}

			if name == defaultProfileName {
				if err := os.Remove(activePath); err != nil && !os.IsNotExist(err) {
					return output.Error(cmd, fmt.Errorf("reset active profile: %w", err))
				}
			} else {
				if err := os.MkdirAll(filepath.Join(base, "profiles", name), 0o700); err != nil {
					return output.Error(cmd, fmt.Errorf("create profile directory: %w", err))
				}
				if err := os.WriteFile(activePath, []byte(name+"\n"), 0o600); err != nil {
					return output.Error(cmd, fmt.Errorf("write active profile: %w", err))
				}
			}

			if output.IsMachineMode(cmd) || wantsEnvelope(cmd) {
				return output.LocalResult(cmd, map[string]any{
					"profile":     name,
					"config_file": cfgPath,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Switched active profile to %s (%s)\n", name, cfgPath)
			return nil
		},
	}
}

func newProfileDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "delete <name>",
		Short:   "Delete a named profile's config and stored keychain credentials",
		Example: "  gemini-api profile delete staging",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if usageRequested(cmd) {
				return emitUsageKDL(cmd, cmd.OutOrStdout())
			}
			if len(args) == 0 {
				return output.UsageHelpError(cmd, errors.New("missing required argument <name>"))
			}
			name, err := validateProfileName(args[0])
			if err != nil {
				return err
			}
			if name == defaultProfileName {
				return usageError(`cannot delete the built-in "default" profile`, `Use "gemini-api auth logout" to clear credentials in the default profile`)
			}
			base, err := profileBaseDir()
			if err != nil {
				return output.Error(cmd, err)
			}
			profDir := filepath.Join(base, "profiles", name)

			if isDryRun(cmd) {
				if output.IsMachineMode(cmd) || wantsEnvelope(cmd) {
					return output.LocalResult(cmd, map[string]any{
						"dry_run": true,
						"local":   true,
						"profile": name,
						"deleted": false,
					})
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "[DRY-RUN] profile delete would remove profile %q (%s); no files modified\n", name, profDir)
				return nil
			}

			if _, err := os.Stat(profDir); err != nil {
				if os.IsNotExist(err) {
					return usageError(fmt.Sprintf("profile %q does not exist", name))
				}
				return output.Error(cmd, err)
			}

			// Clear any OS keychain entries stored under this profile's namespace.
			config.Reset()
			_ = config.Init(profileCLIName(name), "GEMINI")
			_ = config.DeleteStoredSecret("api-key")
			_ = config.DeleteStoredSecret("access-token")
			config.Reset()

			if err := os.RemoveAll(profDir); err != nil {
				return output.Error(cmd, fmt.Errorf("delete profile %q: %w", name, err))
			}

			if stored, _ := readActiveProfileFile(); stored == name {
				_ = os.Remove(filepath.Join(base, activeProfileFile))
			}

			if output.IsMachineMode(cmd) || wantsEnvelope(cmd) {
				return output.LocalResult(cmd, map[string]any{
					"profile": name,
					"deleted": true,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted profile %s\n", name)
			return nil
		},
	}
}

func listProfileNames() ([]string, error) {
	names := []string{defaultProfileName}
	base, err := profileBaseDir()
	if err != nil {
		return names, nil
	}
	entries, err := os.ReadDir(filepath.Join(base, "profiles"))
	if err != nil {
		if os.IsNotExist(err) {
			return names, nil
		}
		return nil, err
	}
	var custom []string
	for _, entry := range entries {
		if entry.IsDir() {
			if valid, err := validateProfileName(entry.Name()); err == nil && valid != defaultProfileName {
				custom = append(custom, valid)
			}
		}
	}
	sort.Strings(custom)
	return append(names, custom...), nil
}
