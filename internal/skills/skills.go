// Package skills discovers SKILL.md workflow definitions from project and user
// directories and exposes their metadata and content to the agent.
package skills

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Skill describes one discovered SKILL.md file.
type Skill struct {
	Name        string
	Description string
	Path        string
	Body        string
}

// Registry holds discovered skills indexed by name.
type Registry struct {
	skills map[string]Skill
	order  []string
}

// Discover scans standard skill directories relative to workdir (plus the
// user's home ~/.gocode/skills) for SKILL.md files.
func Discover(workdir string) *Registry {
	reg := &Registry{skills: map[string]Skill{}}
	dirs := []string{
		filepath.Join(workdir, ".gocode", "skills"),
		filepath.Join(workdir, ".claude", "skills"),
		filepath.Join(workdir, "skills"),
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".gocode", "skills"))
	}
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.EqualFold(d.Name(), "SKILL.md") {
				return nil
			}
			sk, err := parseSkillFile(p)
			if err != nil {
				return nil
			}
			key := strings.ToLower(sk.Name)
			if _, exists := reg.skills[key]; !exists {
				reg.skills[key] = sk
				reg.order = append(reg.order, key)
			}
			return nil
		})
	}
	for _, sk := range loadBuiltinSkills() {
		key := strings.ToLower(sk.Name)
		if _, exists := reg.skills[key]; !exists {
			reg.skills[key] = sk
			reg.order = append(reg.order, key)
		}
	}
	sort.Strings(reg.order)
	return reg
}

// List returns all discovered skills sorted by name.
func (r *Registry) List() []Skill {
	if r == nil {
		return nil
	}
	out := make([]Skill, 0, len(r.order))
	for _, k := range r.order {
		out = append(out, r.skills[k])
	}
	return out
}

// Get looks up a skill by name (case-insensitive).
func (r *Registry) Get(name string) (Skill, bool) {
	if r == nil {
		return Skill{}, false
	}
	sk, ok := r.skills[strings.ToLower(strings.TrimSpace(name))]
	return sk, ok
}

// PromptSummary formats a concise catalog of available skills for the system prompt.
func (r *Registry) PromptSummary() string {
	list := r.List()
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Available skills (call load_skill to read full workflow instructions):\n")
	for _, sk := range list {
		if sk.Description != "" {
			fmt.Fprintf(&b, "- %s: %s\n", sk.Name, sk.Description)
		} else {
			fmt.Fprintf(&b, "- %s\n", sk.Name)
		}
	}
	return strings.TrimSpace(b.String())
}

func parseSkillFile(path string) (Skill, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, err
	}
	return parseSkillBytes(raw, path, filepath.Base(filepath.Dir(path)))
}

func parseSkillBytes(raw []byte, sourcePath, defaultName string) (Skill, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	sk := Skill{
		Name: defaultName,
		Path: sourcePath,
		Body: strings.TrimSpace(text),
	}
	if strings.HasPrefix(text, "---\n") {
		rest := text[4:]
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			fm := rest[:idx]
			sk.Body = strings.TrimSpace(rest[idx+4:])
			for _, line := range strings.Split(fm, "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				k = strings.ToLower(strings.TrimSpace(k))
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				switch k {
				case "name":
					if v != "" {
						sk.Name = v
					}
				case "description":
					sk.Description = v
				}
			}
		}
	}
	if sk.Name == "" || sk.Name == "." {
		return Skill{}, fmt.Errorf("skill missing name: %s", sourcePath)
	}
	return sk, nil
}
