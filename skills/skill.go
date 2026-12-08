// Package skills embeds the Codex skill and AGENTS.md contract that live in
// skills/sagax, so the sagax CLI can install them and the repository can be
// used as a plain skill source.
package skills

import _ "embed"

// SkillMD is the embedded sagax SKILL.md.
//
//go:embed sagax/SKILL.md
var SkillMD string

// AgentsMD is the embedded Kubernetes discovery contract for AGENTS.md.
//
//go:embed sagax/AGENTS.md
var AgentsMD string
