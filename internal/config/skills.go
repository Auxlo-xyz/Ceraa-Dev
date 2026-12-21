package config

import (
	"ceraa/internal/envs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultSkillsDir is where saved skills live: one folder per skill with a
// SKILL.md inside saying when it applies and the steps to run. The doctor
// creates the directory on installation, the prompt points the agent at it,
// and the UIs list it.
const DefaultSkillsDir = "/workspace/ceraa/skills"

// SkillsDir is the directory skills are read from. CERAA_SKILLS_DIR moves it
// for a workspace that lives elsewhere.
func SkillsDir() string {
	if dir := envs.Raw("CERAA_SKILLS_DIR"); dir != "" {
		return dir
	}
	return DefaultSkillsDir
}

// SkillSummary is one saved skill as the UIs show it: the folder name and the
// first line of its SKILL.md.
type SkillSummary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// ListSkills reads the skills directory. A skill is a folder holding a
// SKILL.md; anything else in there is not a skill and is ignored. A missing
// directory is no skills, not an error, so a fresh install renders an empty
// list instead of a failure.
func ListSkills() ([]SkillSummary, error) {
	entries, err := os.ReadDir(SkillsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return []SkillSummary{}, nil
		}
		return nil, err
	}
	list := []SkillSummary{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		body, err := os.ReadFile(filepath.Join(SkillsDir(), entry.Name(), "SKILL.md"))
		if err != nil {
			continue
		}
		list = append(list, SkillSummary{Name: entry.Name(), Description: firstSkillLine(body)})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// firstSkillLine is the first line worth showing: the first non-empty line of
// the file with its markdown heading markers stripped, clipped to what a UI
// row can carry.
func firstSkillLine(body []byte) string {
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > 120 {
			line = strings.TrimSpace(line[:117]) + "..."
		}
		return line
	}
	return ""
}
