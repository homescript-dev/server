package ai

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"homescript-server/internal/events"
	"homescript-server/internal/scenes"
	"homescript-server/internal/types"
)

//go:embed reference.md
var reference string

// ErrDisabled is returned when no provider is configured.
var ErrDisabled = errors.New("AI is not configured (see --ai-provider)")

// Devices is what the assistant needs to know about devices.
type Devices interface {
	ListDevices() []*types.Device
	Get(id string) (map[string]interface{}, error)
}

// File is a proposed file. Old holds the current content if it exists.
type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Exists  bool   `json:"exists"`
	Old     string `json:"old,omitempty"`
}

// Proposal is a generated automation waiting to be applied.
type Proposal struct {
	ID       string    `json:"id"`
	Prompt   string    `json:"prompt"`
	Summary  string    `json:"summary"`
	Notes    string    `json:"notes,omitempty"`
	Files    []File    `json:"files"`
	Model    string    `json:"model"`
	Attempts int       `json:"attempts"`
	Created  time.Time `json:"created"`
	Applied  bool      `json:"applied"`
}

// Assistant generates automations and explains traces.
type Assistant struct {
	provider   Provider
	configPath string
	devices    Devices
	scenes     *scenes.Manager
	language   string

	mu        sync.Mutex
	proposals map[string]*Proposal
	order     []string
}

// New creates an assistant. provider may be nil (AI disabled).
func New(provider Provider, configPath string, devices Devices, sm *scenes.Manager, language string) *Assistant {
	if language == "" {
		language = "English"
	}
	return &Assistant{
		provider:   provider,
		configPath: configPath,
		devices:    devices,
		scenes:     sm,
		language:   language,
		proposals:  make(map[string]*Proposal),
	}
}

// Enabled reports whether a provider is configured.
func (a *Assistant) Enabled() bool { return a != nil && a.provider != nil }

// Model returns the provider name.
func (a *Assistant) Model() string {
	if !a.Enabled() {
		return ""
	}
	return a.provider.Name()
}

var generateSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"summary": map[string]any{"type": "string", "description": "What the automation does, 1-3 sentences, in the user's language"},
		"files": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Path relative to the config directory, under events/, scenes/, modes/ or rooms/"},
					"content": map[string]any{"type": "string", "description": "Complete file content"},
				},
				"required":             []string{"path", "content"},
				"additionalProperties": false,
			},
		},
		"notes": map[string]any{"type": "string", "description": "Assumptions, missing devices or things the user should check; empty if none"},
	},
	"required":             []string{"summary", "files", "notes"},
	"additionalProperties": false,
}

type generated struct {
	Summary string    `json:"summary"`
	Files   []genFile `json:"files"`
	Notes   string    `json:"notes"`
}

type genFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

const maxAttempts = 3

// Generate asks the model for an automation and validates the result,
// feeding errors back to the model (up to maxAttempts). Nothing is written
// until Apply.
func (a *Assistant) Generate(ctx context.Context, prompt string) (*Proposal, error) {
	if !a.Enabled() {
		return nil, ErrDisabled
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, errors.New("empty request")
	}

	system := a.systemPrompt()
	msgs := []Message{{Role: "user", Content: prompt}}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		reply, err := a.provider.Complete(ctx, Request{System: system, Messages: msgs, Schema: generateSchema, Effort: "high"})
		if err != nil {
			return nil, err
		}

		var g generated
		if err := json.Unmarshal([]byte(extractJSON(reply)), &g); err != nil {
			lastErr = fmt.Errorf("reply is not valid JSON: %v", err)
		} else if problems := a.validate(g); len(problems) > 0 {
			lastErr = errors.New(strings.Join(problems, "; "))
		} else {
			return a.store(prompt, g, attempt), nil
		}

		msgs = append(msgs,
			Message{Role: "assistant", Content: reply},
			Message{Role: "user", Content: "The result has problems, fix them and reply with the complete corrected JSON:\n- " +
				strings.ReplaceAll(lastErr.Error(), "; ", "\n- ")})
	}
	return nil, fmt.Errorf("no valid automation after %d attempts: %w", maxAttempts, lastErr)
}

// deviceRef finds device ids passed to device.* and scene definitions.
var deviceRef = regexp.MustCompile(`device\.(?:get|set|call|wait|history|stats|trend)\(\s*["']([^"']+)["']`)

func (a *Assistant) validate(g generated) []string {
	var problems []string
	if len(g.Files) == 0 {
		problems = append(problems, "no files")
	}

	known := map[string]bool{}
	for _, d := range a.devices.ListDevices() {
		known[d.ID] = true
	}

	seen := map[string]bool{}
	for _, f := range g.Files {
		clean, err := a.cleanPath(f.Path)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if seen[clean] {
			problems = append(problems, clean+": duplicate path")
		}
		seen[clean] = true

		problems = append(problems, a.validateFile(clean, f.Content, known, g)...)
	}
	return problems
}

// cleanPath normalizes a relative path and rejects anything escaping the
// config directory.
func (a *Assistant) cleanPath(p string) (string, error) {
	p = strings.TrimPrefix(strings.TrimSpace(p), "config/")
	clean := filepath.ToSlash(filepath.Clean(p))
	if p == "" || filepath.IsAbs(p) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%q: path must be relative to the config directory", p)
	}
	return clean, nil
}

func (a *Assistant) store(prompt string, g generated, attempts int) *Proposal {
	p := &Proposal{
		ID:       fmt.Sprintf("p%d", time.Now().UnixNano()),
		Prompt:   prompt,
		Summary:  g.Summary,
		Notes:    g.Notes,
		Model:    a.provider.Name(),
		Attempts: attempts,
		Created:  time.Now(),
	}
	for _, f := range g.Files {
		clean, _ := a.cleanPath(f.Path)
		file := File{Path: clean, Content: f.Content}
		if old, err := os.ReadFile(filepath.Join(a.configPath, filepath.FromSlash(clean))); err == nil {
			file.Exists, file.Old = true, string(old)
		}
		p.Files = append(p.Files, file)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.proposals[p.ID] = p
	a.order = append(a.order, p.ID)
	for len(a.order) > 20 {
		delete(a.proposals, a.order[0])
		a.order = a.order[1:]
	}
	return p
}

// Proposals returns stored proposals, newest first.
func (a *Assistant) Proposals() []*Proposal {
	if a == nil {
		return []*Proposal{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*Proposal, 0, len(a.order))
	for i := len(a.order) - 1; i >= 0; i-- {
		out = append(out, a.proposals[a.order[i]])
	}
	return out
}

// Apply writes a proposal's files. Existing files are kept as
// <name>.bak-<timestamp> (ignored by the router).
func (a *Assistant) Apply(id string) ([]string, error) {
	if a == nil {
		return nil, ErrDisabled
	}
	a.mu.Lock()
	p, ok := a.proposals[id]
	a.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("proposal %s not found", id)
	}

	var written []string
	stamp := time.Now().Format("20060102-150405")
	for _, f := range p.Files {
		path := filepath.Join(a.configPath, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return written, err
		}
		if old, err := os.ReadFile(path); err == nil {
			if err := os.WriteFile(path+".bak-"+stamp, old, 0644); err != nil {
				return written, err
			}
		}
		// Write to a temp file and rename so the router never sees a half-written script.
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(f.Content), 0644); err != nil {
			return written, err
		}
		if err := os.Rename(tmp, path); err != nil {
			return written, err
		}
		written = append(written, f.Path)
	}

	a.mu.Lock()
	p.Applied = true
	a.mu.Unlock()

	if a.scenes != nil {
		for _, f := range written {
			if strings.HasPrefix(f, "scenes/") {
				_ = a.scenes.Load()
				break
			}
		}
	}
	return written, nil
}

// Explain describes in plain language why an event happened and what it caused.
func (a *Assistant) Explain(ctx context.Context, tr events.Trace) (string, error) {
	if !a.Enabled() {
		return "", ErrDisabled
	}
	traceJSON, _ := json.MarshalIndent(tr, "", "  ")

	// Include the scripts involved so the model can say why they acted.
	scripts := map[string]bool{}
	for _, step := range tr.Chain {
		for _, s := range step.Event.ScriptNames {
			scripts[s] = true
		}
		if step.Command != nil {
			scripts[step.Command.Script] = true
		}
	}
	for _, c := range tr.Commands {
		scripts[c.Script] = true
	}
	var b strings.Builder
	b.WriteString("Trace (chain[0] is the event in question, then what caused it; commands/effects are what it caused):\n```json\n")
	b.Write(traceJSON)
	b.WriteString("\n```\n")
	for _, s := range sortedKeys(scripts) {
		if !strings.HasSuffix(s, ".lua") {
			continue
		}
		path, err := a.cleanPath(s)
		if err != nil {
			continue
		}
		if src, err := os.ReadFile(filepath.Join(a.configPath, filepath.FromSlash(path))); err == nil {
			fmt.Fprintf(&b, "\nScript %s:\n```lua\n%s\n```\n", path, src)
		}
	}

	system := "You explain what happened in a home automation system, for the home owner. " +
		"Be concrete: which device changed, which event or script caused it and why (quote the condition from the script), " +
		"and what it triggered. If the cause is unknown (no command matched), say the change came from the device itself " +
		"or from outside the server (a physical switch, another app). Plain text, no markdown headings, at most 8 short lines. " +
		"Answer in " + a.language + ".\n\n" + reference
	return a.provider.Complete(ctx, Request{System: system, Messages: []Message{{Role: "user", Content: b.String()}}, Effort: "medium"})
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// systemPrompt describes the API and the current home.
func (a *Assistant) systemPrompt() string {
	var b strings.Builder
	b.WriteString("You write automations for homescript-server. Reply with a JSON object: summary, files (path + complete content) and notes. ")
	b.WriteString("Write the summary and notes in the language of the user's request; code comments in English. ")
	b.WriteString("Use only devices and attributes listed below. Prefer small, readable scripts and new files; ")
	b.WriteString("do not change existing scripts unless the request asks for it. ")
	b.WriteString("If the request cannot be done with these devices, return the closest useful automation and explain in notes.\n\n")
	b.WriteString(reference)

	b.WriteString("\n\n# This home\n\n## Devices (id, type, attributes, actions, current state)\n")
	devs := a.devices.ListDevices()
	sort.Slice(devs, func(i, j int) bool { return devs[i].ID < devs[j].ID })
	for i, d := range devs {
		if i >= 300 {
			fmt.Fprintf(&b, "... and %d more devices\n", len(devs)-i)
			break
		}
		state, _ := a.devices.Get(d.ID)
		stateJSON, _ := json.Marshal(compactState(state))
		fmt.Fprintf(&b, "- `%s`", d.ID)
		if d.Name != "" && d.Name != d.ID {
			fmt.Fprintf(&b, " (%s)", d.Name)
		}
		fmt.Fprintf(&b, " type=%s", d.Type)
		if len(d.Attributes) > 0 {
			fmt.Fprintf(&b, " attributes=[%s]", strings.Join(d.Attributes, ", "))
		}
		if len(d.Actions) > 0 {
			fmt.Fprintf(&b, " actions=[%s]", strings.Join(d.Actions, ", "))
		}
		fmt.Fprintf(&b, " state=%s\n", stateJSON)
	}

	if a.scenes != nil {
		if names := a.scenes.List(); len(names) > 0 {
			fmt.Fprintf(&b, "\n## Scenes\n%s\n", strings.Join(names, ", "))
		}
	}

	if names := listDirs(filepath.Join(a.configPath, "modes")); len(names) > 0 {
		fmt.Fprintf(&b, "\n## Modes\n%s\n", strings.Join(names, ", "))
	}
	for _, room := range listDirs(filepath.Join(a.configPath, "rooms")) {
		if entries, err := os.ReadDir(filepath.Join(a.configPath, "rooms", room)); err == nil {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if !strings.Contains(b.String(), "\n## Rooms\n") {
				b.WriteString("\n## Rooms\n")
			}
			fmt.Fprintf(&b, "- %s: %s\n", room, strings.Join(names, ", "))
		}
	}

	existing := a.listScripts()
	if len(existing) > 0 {
		b.WriteString("\n## Existing scripts\n")
		for i, s := range existing {
			if i >= 300 {
				fmt.Fprintf(&b, "... and %d more\n", len(existing)-i)
				break
			}
			b.WriteString("- " + s + "\n")
		}
	}
	return b.String()
}

// compactState drops noisy attributes and long values from a device state.
func compactState(state map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(state))
	for k, v := range state {
		if k == "linkquality" || k == "last_seen" || k == "update" {
			continue
		}
		if s, ok := v.(string); ok && len(s) > 80 {
			v = s[:80] + "…"
		}
		if _, ok := v.([]byte); ok {
			continue
		}
		out[k] = v
	}
	return out
}

func (a *Assistant) listScripts() []string {
	var out []string
	_ = filepath.WalkDir(a.configPath, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".lua") && !strings.Contains(path, string(filepath.Separator)+".") {
			if rel, err := filepath.Rel(a.configPath, path); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}
