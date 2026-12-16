package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/gammons/slk/internal/agent"
)

// agentSocketEnv overrides the agent socket path, as
// SLK_CONTROL_SOCKET does for the control socket.
const agentSocketEnv = "SLK_AGENT_SOCKET"

func agentSocketPath() string {
	if p := os.Getenv(agentSocketEnv); p != "" {
		return p
	}
	return filepath.Join(xdgData(), "agent.sock")
}

func agentConfigPath() string {
	return filepath.Join(xdgConfig(), "agent.toml")
}

// loadAgentConfig reads the agent policy. A missing file is the
// read-only default. A file that does not parse or validate is an
// error, never a fallback to the default: a policy with a typo must not
// silently turn into a different policy.
func loadAgentConfig(path string) (agent.Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return agent.Config{}, nil
	}
	if err != nil {
		return agent.Config{}, fmt.Errorf("reading %s: %w", path, err)
	}
	var cfg agent.Config
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return agent.Config{}, fmt.Errorf("parsing %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return agent.Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}
