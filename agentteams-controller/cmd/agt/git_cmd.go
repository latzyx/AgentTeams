package main

import (
	"errors"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitcli"
	"github.com/spf13/cobra"
)

func gitCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:                "git <prepare|status|diff|commit> <task-id> [flags]",
		Short:              "Drive the control-plane GitBroker API (prepare/status/diff/commit)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			code := gitcli.Run(args, cmd.OutOrStdout(), cmd.ErrOrStderr())
			if code != 0 {
				cmd.SilenceErrors = true
				cmd.SilenceUsage = true
				return errors.New("agentteams-git failed")
			}
			return nil
		},
	}
	return cmd
}
