// Copyright 2026 The A2A Authors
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

package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/a2aproject/a2a-serve/internal/agentctl"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agentprofile"
	"github.com/a2aproject/a2a-serve/internal/clierr"
	"github.com/a2aproject/a2a-serve/internal/flagparse"
)

func newConfigSetCmd(cfg *globalConfig, sf *serverFlags) *cobra.Command {
	var (
		flags   settingsFlags
		dryRun  bool
		restart bool
		yes     bool
	)
	cmd := &cobra.Command{
		Use:   "set <flags>",
		Short: "Change settings with the flags of `a2a-serve start <agent>`, and the settings only it takes",
		Long: `Change settings with the flags of ` + "`a2a-serve start <agent>`" + `, and the
operational settings only config set takes: limits, network-provider
options, backups and Google sign-in. Messengers are set with
` + "`a2a-serve messenger add`" + `. With --agent, config set also creates an
agent, to be started with ` + "`a2a-serve start`" + `. Scalars are
overwritten. List entries are added, or replace the entry with the same key:
--secret by name, --env by NAME, --mount by destination, and the other
lists by value. Remove entries with ` + "`a2a-serve config unset`" + `. When a change
alters who may call the agent, it prints who may call afterwards.

` + flagparse.SecretHelp,
		Example: `  a2a-serve config set --sandbox local --allow-tools read,search --secret ANTHROPIC_API_KEY
  a2a-serve config set --tailscale-authkey - --restart
  a2a-serve config set --mount ~/docs:/docs:ro --dry-run`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := sf.agentDir()
			// With --agent, a new agent is configured before its first
			// start, such as with the credentials a headless start needs.
			if errors.Is(err, agentdir.ErrNotFound) && flags.s.Harness != "" {
				d, err = harnessDir(sf.dir)
			}
			if errors.Is(err, agentdir.ErrNotFound) && flags.s.Harness == "" {
				return withCreateHint(err)
			}
			if err != nil {
				return err
			}
			s, err := flags.settings(cfg.secretReader(cfg.stderr()))
			if err != nil {
				return err
			}
			if !dryRun {
				if s.NetworkProvider, err = installNetworkProvider(cmd.Context(), cfg, s.NetworkProvider, yes); err != nil {
					return err
				}
			}
			res, err := agentctl.Set(cmd.Context(), d, sf.controlClient(d), s, dryRun)
			if err != nil {
				return err
			}
			return printConfigChange(cmd.Context(), cfg, sf, d, res, restart)
		},
	}
	flags.register(cmd, agentdir.AgentFlag|agentdir.CoreFlags|agentdir.OperationalFlags)
	cmd.SetUsageFunc(sectionedUsage)
	hideImageWithoutDocker(cmd, sf.agentDir)
	f := cmd.Flags()
	f.BoolVar(&dryRun, "dry-run", false, "Print the diff without saving")
	f.BoolVar(&restart, "restart", false, restartUsage)
	addYesFlag(f, &yes)
	return cmd
}

// withCreateHint adds to the no-agent error of `config set` that --agent
// creates the agent.
func withCreateHint(err error) error {
	ce := clierr.NoAgent(err)
	ce.Hint = "add --agent <agent> (" + strings.Join(agentprofile.ProfileNames(), ", ") + ") to create one here"
	return ce
}

// isAgentStart reports whether cmd is `start <agent>`, whose agent `config
// set --agent` takes, unlike the test servers of `start`.
func isAgentStart(cmd *cobra.Command) bool {
	if !cmd.HasParent() || cmd.Parent().Name() != "start" {
		return false
	}
	return cmd.Name() == agentdir.HarnessACP || slices.Contains(agentprofile.ProfileNames(), cmd.Name())
}

// configSetOnlyHint points an unknown flag of `start`, given in msg, at
// `config set` if it takes the flag, or returns "". Where `start` finds no
// agent, `config set` needs --agent to create it first.
func configSetOnlyHint(cmd *cobra.Command, msg string) string {
	name, ok := strings.CutPrefix(msg, "unknown flag: --")
	if !ok || (cmd.Name() != "start" && !isAgentStart(cmd)) {
		return ""
	}
	set, _, err := cmd.Root().Find([]string{"config", "set"})
	if err != nil || set.Flags().Lookup(name) == nil {
		return ""
	}
	var dir, dirFlag string
	if f := cmd.Flags().Lookup("dir"); f != nil && f.Changed {
		dir = f.Value.String()
		dirFlag = " " + agentdir.ShellJoin([]string{"--dir", dir})
	}
	d, err := harnessDir(dir)
	if err != nil || d.Exists() {
		return fmt.Sprintf("--%s is a setting of `%s`: run `%s --%s <value>%s`, then `%s%s`", name, set.CommandPath(), set.CommandPath(), name, dirFlag, cmd.CommandPath(), dirFlag)
	}
	kind := "<agent>"
	if cmd.Name() != "start" {
		kind = cmd.Name()
	}
	return fmt.Sprintf("--%s is a setting of `%s`: run `%s --agent %s --%s <value>%s` to create the agent, then `%s%s`", name, set.CommandPath(), set.CommandPath(), kind, name, dirFlag, cmd.CommandPath(), dirFlag)
}
