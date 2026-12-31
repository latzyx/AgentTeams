// Package all blank-imports every built-in IM adapter so their init()
// registrations run when the controller wires the IM service.
package all

import (
	_ "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/adapters/dingtalk"
	_ "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/adapters/feishu"
	_ "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/adapters/mock"
	_ "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/adapters/wechatofficial"
	_ "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/adapters/wecom"
)
