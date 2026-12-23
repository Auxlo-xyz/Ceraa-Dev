package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/envs"
	"ceraa/internal/logger"
)

const noteLearnPrompt = `You maintain concise operational Markdown notes per project.
Given the existing note (if any), the compaction summary, and condensed excerpts from the folded turns, extract ONLY genuinely new, durable operational facts worth remembering in future sessions:
- build/deploy/test commands, flags, or directory requirements
- environment/runtime quirks and their proven fixes
- settled architectural choices and invariants

Ignore passing task status, one-off file lists, what is next, or anything already present in the existing note.
Durable facts about the person are not yours to extract: the session records those itself under "Memory Harvest" in its summary.
Reply ONLY with one JSON object:
{"about":"short one-line summary if existing note has none","tags":["tag"],"decisions":["decision or invariant"],"facts":["operational fact or fix"]}
If nothing durable and new was learned, return {"decisions":[],"facts":[]}.`

// NoteLearnConfig configures compaction-triggered operational note extraction.
type NoteLearnConfig struct {
	Main     llm.ProviderConfig
	NotesDir string
	WorkDir  string
	// SessionDir locates the session store so learning can resolve the
	// folded session's privacy scope. Empty learns as owner, the
	// operator-surface default.
	SessionDir string
}

type parsedLearnedNotes struct {
	About     string   `json:"about"`
	Tags      []string `json:"tags"`
	Decisions []string `json:"decisions"`
	Facts     []string `json:"facts"`
}

// NoteLearner returns a Compactor.Learn hook that records durable knowledge
// from each compaction into NotesDir.
//
// By default it extracts settled decisions, lessons learnt, and errors/fixes
// deterministically from the compacted summary in <1ms without extra LLM calls.
// When a dedicated lightweight model is configured via CERAA_NOTE_LEARNER_* or
// CERAA_PROPOSER_* (or CERAA_NOTE_LEARNER=1), distillation runs asynchronously
// in a bounded goroutine so compaction itself never stalls.
func NoteLearner(cfg NoteLearnConfig) func(context.Context, string, []sessionstore.Message, string) {
	notesDir := strings.TrimSpace(cfg.NotesDir)
	if notesDir == "" {
		notesDir = config.NotesDir()
	}
	learnCfg, useLLM := noteLearnConfigFromENV(cfg.Main)
	return func(_ context.Context, sessionID string, discarded []sessionstore.Message, memory string) {
		if strings.TrimSpace(memory) == "" || notesDir == "" {
			return
		}
		// Everything learned from this fold inherits the folded
		// session's privacy scope: group facts stay in the group,
		// owner facts stay owner-private. The model never chooses.
		privacy := config.PrivacyOwner
		if cfg.SessionDir != "" {
			if store, err := sessionstore.New(cfg.SessionDir); err == nil && store.Exists(sessionID) {
				if sess, err := store.Load(sessionID); err == nil && sess.Scope != "" {
					privacy = sess.Scope
				}
			}
		}
		slug := config.NoteSlug(cfg.WorkDir, sessionID)
		workDir := config.NoteWorkDir(cfg.WorkDir)
		if !useLLM {
			update := extractDeterministicMemoryNotes(memory, workDir)
			update.Privacy = privacy
			update.SessionID = sessionID
			if err := config.UpsertNote(notesDir, slug, update); err != nil {
				logger.Warn(fmt.Sprintf("compaction note upsert failed (%s): %v", slug, err))
			}
			return
		}

		// Compact discarded excerpt on caller thread so the background goroutine
		// holds only a small bounded string rather than the discarded slice.
		excerpt := condenseDiscardedForNotes(discarded, 3000)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			update, ok := distillNotesWithLLM(ctx, learnCfg, notesDir, slug, workDir, memory, excerpt, privacy)
			if !ok {
				update = extractDeterministicMemoryNotes(memory, workDir)
			}
			update.Privacy = privacy
			update.SessionID = sessionID
			if err := config.UpsertNote(notesDir, slug, update); err != nil {
				logger.Warn(fmt.Sprintf("async compaction note upsert failed (%s): %v", slug, err))
			}
		}()
	}
}

func noteLearnConfigFromENV(main llm.ProviderConfig) (llm.ProviderConfig, bool) {
	url := envs.Get("NOTE_LEARNER_URL")
	model := envs.Get("NOTE_LEARNER_MODEL")
	key := envs.Get("NOTE_LEARNER_KEY")
	flag := strings.ToLower(strings.TrimSpace(envs.Get("NOTE_LEARNER")))
	explicit := url != "" || model != "" || key != "" || flag == "1" || flag == "true" || flag == "yes"
	if !explicit {
		pURL := envs.Get("PROPOSER_URL")
		pModel := envs.Get("PROPOSER_MODEL")
		pKey := envs.Get("PROPOSER_KEY")
		if pURL != "" || pModel != "" || pKey != "" {
			url, model, key = pURL, pModel, pKey
			explicit = true
		}
	}
	if !explicit {
		return llm.ProviderConfig{}, false
	}
	cfg := llm.ProviderConfig{
		BaseURL: url,
		Model:   model,
		APIKey:  key,
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = main.BaseURL
	}
	if cfg.Model == "" {
		cfg.Model = main.Model
	}
	if cfg.APIKey == "" && strings.EqualFold(cfg.BaseURL, main.BaseURL) {
		cfg.APIKey = main.APIKey
	}
	if cfg.BaseURL == "" || cfg.Model == "" || cfg.APIKey == "" {
		return cfg, false
	}
	return cfg, true
}

func distillNotesWithLLM(ctx context.Context, cfg llm.ProviderConfig, notesDir, slug, workDir, memory, excerpt, privacy string) (config.NoteUpdate, bool) {
	existing := ""
	// The existing note joins the prompt only when it belongs to this
	// fold's privacy scope: an owner note must not ride into a group
	// fold's model call.
	if raw, err := os.ReadFile(filepath.Join(notesDir, slug+".md")); err == nil && config.NotePrivacy(filepath.Join(notesDir, slug+".md")) == privacy {
		existing = string(raw)
		if len(existing) > 4096 {
			existing = existing[:4096]
		}
	}

	var promptBody strings.Builder
	promptBody.WriteString("PROJECT SLUG: " + slug + "\n")
	if workDir != "" {
		promptBody.WriteString("WORKDIR: " + workDir + "\n")
	}
	if existing != "" {
		promptBody.WriteString("\nEXISTING NOTE:\n" + existing + "\n")
	}
	promptBody.WriteString("\nCOMPACTION SUMMARY:\n" + memory + "\n")
	if excerpt != "" {
		promptBody.WriteString("\nDISCARDED EXCERPT:\n" + excerpt + "\n")
	}

	client := llm.New(cfg)
	var out strings.Builder
	err := client.Stream(ctx, llm.StreamRequest{
		Messages: []llm.Item{
			{Kind: "text", Role: llm.RoleSystem, Text: noteLearnPrompt},
			{Kind: "text", Role: llm.RoleUser, Text: promptBody.String()},
		},
		MaxTokens: 1024,
	}, func(delta llm.ProviderResponse) {
		out.WriteString(delta.Content)
	})
	if err != nil {
		return config.NoteUpdate{}, false
	}
	parsed, ok := parseLearnedNotes(out.String())
	if !ok {
		return config.NoteUpdate{}, false
	}
	return config.NoteUpdate{
		About:     parsed.About,
		WorkDir:   workDir,
		Tags:      parsed.Tags,
		UpdatedAt: time.Now(),
		Decisions: parsed.Decisions,
		Facts:     parsed.Facts,
	}, true
}

func parseLearnedNotes(raw string) (parsedLearnedNotes, bool) {
	trimmed := strings.TrimSpace(raw)
	start := strings.Index(trimmed, "{")
	end := strings.LastIndex(trimmed, "}")
	if start < 0 || end < start {
		return parsedLearnedNotes{}, false
	}
	var parsed parsedLearnedNotes
	if err := json.Unmarshal([]byte(trimmed[start:end+1]), &parsed); err != nil {
		return parsedLearnedNotes{}, false
	}
	return parsed, true
}

func extractDeterministicMemoryNotes(memory, workDir string) config.NoteUpdate {
	var about string
	var decisions, facts []string

	section := ""
	inRecordedLog := false
	for _, line := range strings.Split(memory, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			section = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "##")))
			inRecordedLog = false
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if low := strings.ToLower(trimmed); strings.HasPrefix(low, "files touched, from the record") ||
			strings.HasPrefix(low, "recorded (tool log") {
			inRecordedLog = true
			continue
		}
		if inRecordedLog {
			low := strings.ToLower(trimmed)
			if strings.HasSuffix(low, "(read)") || strings.HasSuffix(low, "(write)") || strings.HasSuffix(low, "(read, write)") ||
				strings.Contains(low, "more recorded files elided") ||
				(strings.HasPrefix(low, "…and ") && strings.HasSuffix(low, " more")) {
				continue
			}
			inRecordedLog = false
		}
		// Current headings first, legacy headings beside them: stored
		// summaries keep the old names for good, and both must extract
		// the same way. The goal section is matched exactly so the
		// Goal Lock block after Decisions is never read as the goal.
		switch {
		case section == "goal" || strings.HasPrefix(section, "objective"):
			if about == "" {
				about = trimmed
			}
		case strings.HasPrefix(section, "decisions"):
			decisions = append(decisions, trimmed)
		case section == "lessons" || section == "what went wrong" ||
			strings.HasPrefix(section, "design lessons"), strings.HasPrefix(section, "errors & fixes"):
			facts = append(facts, trimmed)
		}
	}

	if len(decisions) > 6 {
		decisions = decisions[:6]
	}
	if len(facts) > 6 {
		facts = facts[:6]
	}

	return config.NoteUpdate{
		About:     about,
		WorkDir:   workDir,
		Tags:      []string{"compaction"},
		UpdatedAt: time.Now(),
		Decisions: decisions,
		Facts:     facts,
	}
}

func condenseDiscardedForNotes(msgs []sessionstore.Message, maxBytes int) string {
	var b strings.Builder
	for _, msg := range msgs {
		if b.Len() >= maxBytes {
			break
		}
		switch msg.Role {
		case llm.RoleUser:
			// The recall block is stripped, not used to skip the message: the
			// user's actual words follow it and are what a note should learn.
			text := strings.TrimSpace(compaction.StripRelatedMemory(msg.Content))
			if text == "" || strings.HasPrefix(text, "[system note]") {
				continue
			}
			if len(text) > 220 {
				text = text[:220]
			}
			b.WriteString("user: " + strings.Join(strings.Fields(text), " ") + "\n")
		case llm.RoleAssistant:
			for _, tc := range msg.ToolCalls {
				if b.Len() >= maxBytes {
					break
				}
				args := strings.Join(strings.Fields(tc.Args), " ")
				if len(args) > 160 {
					args = args[:160]
				}
				b.WriteString("tool " + tc.Name + ": " + args + "\n")
			}
		}
	}
	return strings.TrimSpace(b.String())
}
