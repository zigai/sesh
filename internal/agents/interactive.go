//go:build linux || darwin

package agents

import (
	"github.com/zigai/aht/v2/pkg/aht"
)

func nonInteractiveAgent(agent aht.Session) bool {
	if agent.Harness == aht.HarnessPi {
		native := agent.Observations.Native

		return native == nil || nativeInteractionMode(agent) != "tui" ||
			agent.Process == nil || !agent.Process.Complete() || !native.Process.Equal(*agent.Process)
	}

	switch nativeInteractionMode(agent) {
	case "print", "json", "rpc", "headless", "batch", "acp":
		return true
	case "tui":
		return false
	}

	if agent.Process == nil || agent.Process.PID <= 0 {
		return false
	}

	return NonInteractiveArguments(agent.Harness, agentProcessArguments(agent.Process.PID))
}

func nativeInteractionMode(agent aht.Session) string {
	native := agent.Observations.Native
	if native == nil || agent.Harness == "" {
		return ""
	}

	return native.Attributes[string(agent.Harness)+"_interaction_mode"]
}
