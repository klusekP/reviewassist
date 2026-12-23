package services

import (
	"slices"
	"testing"
)

// The reviewed branch is untrusted: its settings and hooks must not be loaded.
func TestReviewArgsIsolateTheAgent(t *testing.T) {
	args := reviewArgs(&ReviewConfig{AgentMaxTurns: 5})
	i := slices.Index(args, "--setting-sources")
	if i < 0 || args[i+1] != "" {
		t.Errorf("settings are loaded: %q", args)
	}
	if !slices.Contains(args, "--strict-mcp-config") {
		t.Errorf("MCP servers are loaded: %q", args)
	}
	if i = slices.Index(args, "--tools"); i < 0 || args[i+1] != "Read,Grep,Glob,Bash" {
		t.Errorf("tools are not limited: %q", args)
	}
}

func TestAgentEnvCacheTTL(t *testing.T) {
	t.Setenv(agentCacheTTLEnv, "")
	if env := agentEnv(false); env[len(env)-1] != agentCacheTTLEnv+"=5m" {
		t.Errorf("default TTL not set last: %q", env[len(env)-1])
	}
	t.Setenv(agentCacheTTLEnv, "1h")
	env := agentEnv(false)
	if !slices.Contains(env, agentCacheTTLEnv+"=1h") || slices.Contains(env, agentCacheTTLEnv+"=5m") {
		t.Error("the user's TTL was overridden")
	}
}
