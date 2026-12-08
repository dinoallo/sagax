package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dinoallo/sagax/internal/skill"
)

const (
	agentsBegin = "<!-- sagax:begin -->"
	agentsEnd   = "<!-- sagax:end -->"
)

func installSkill(scope string) (string, error) {
	switch scope {
	case "user":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return writeSkillFile(filepath.Join(home, ".codex", "skills", "sagax", "SKILL.md"))
	case "project":
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get working directory: %w", err)
		}
		return writeSkillFile(filepath.Join(cwd, ".agents", "skills", "sagax", "SKILL.md"))
	default:
		return "", fmt.Errorf("invalid skill scope %q; expected user or project", scope)
	}
}

func writeSkillFile(path string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create skill directory: %w", err)
	}
	if err := atomicWriteFile(path, []byte(skill.SkillMD), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func writeInstructions(scope string) (string, error) {
	var path string
	switch scope {
	case "user":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		path = filepath.Join(home, ".codex", "AGENTS.md")
	case "project":
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get working directory: %w", err)
		}
		path = filepath.Join(cwd, "AGENTS.md")
	default:
		return "", fmt.Errorf("invalid instructions scope %q; expected user or project", scope)
	}
	block := agentsBegin + "\n" + strings.TrimRight(skill.AgentsMD, "\n") + "\n" + agentsEnd + "\n"
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	content := string(existing)
	begin := strings.Index(content, agentsBegin)
	end := strings.Index(content, agentsEnd)
	if begin >= 0 && end >= begin {
		end += len(agentsEnd)
		content = content[:begin] + block + content[end:]
	} else {
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		content += block
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create instructions directory: %w", err)
	}
	if err := atomicWriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return path, nil
}
