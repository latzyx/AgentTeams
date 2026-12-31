package main

import (
	"os"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitcli"
)

func main() {
	os.Exit(gitcli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
