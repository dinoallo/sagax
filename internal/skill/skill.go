// Package skill embeds the Codex skill and AGENTS.md contract.
package skill

import _ "embed"

// SkillMD is the embedded sagax SKILL.md.
//
//go:embed SKILL.md
var SkillMD string

// AgentsMD is the embedded Kubernetes discovery contract for AGENTS.md.
//
//go:embed AGENTS.md
var AgentsMD string
