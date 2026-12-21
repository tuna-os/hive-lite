package agent

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// positiveIntEnv reads an opt-in positive integer setting. Empty and zero
// keep the corresponding behavior disabled; malformed values are reported and
// ignored so a typo cannot silently change host behavior.
func positiveIntEnv(name string, logger *slog.Logger) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return 0
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		if logger != nil {
			logger.Warn("invalid positive integer environment setting; ignoring", "name", name, "value", value)
		}
		return 0
	}
	return n
}

// hostSessionLimitErrorLocked reserves no slot itself; callers serialize the
// check with launch state under m.mu. A restart of an existing session does
// not consume an additional host slot.
func (m *Manager) hostSessionLimitErrorLocked(agent *AgentProcess) error {
	limit := m.maxConcurrentSessions
	if limit <= 0 || agent.launching || agent.State == StateRunning || agent.State == StatePaused {
		return nil
	}
	active := 0
	for _, candidate := range m.agents {
		if candidate == agent {
			continue
		}
		if candidate.launching || candidate.State == StateRunning || candidate.State == StatePaused {
			active++
		}
	}
	if active >= limit {
		return fmt.Errorf("host max concurrent sessions limit reached (%d)", limit)
	}
	return nil
}
