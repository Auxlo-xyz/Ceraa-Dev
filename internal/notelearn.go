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

Ignore transient task status, one-off file lists, "next steps", or anything already present in the existing note.
Also extract durable facts about the person, stated by the user in the excerpt: preferences, constraints, profile facts, and settled personal decisions. One fact per claim, one sentence. Type is one of profile, preference, constraint, goal, decision, person. Confidence is high when the user stated it plainly, medium when strongly implied, low when guessing. Never invent a claim the excerpt does not support.
Reply ONLY with one JSON object:
{"about":"short one-line summary if existing note has none","tags":["tag"],"decisions":["decision or invariant"],"facts":["operational fact or fix"],"claims":[{"type":"preference","text":"one durable fact","confidence":"high","triggers":["word"],"key":"stable.fact_key","entities":["Exact Name"]}]}
If nothing durable and new was learned, return {"decisions":[],"facts":[],"claims":[]}.`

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
	About     string        `json:"about"`
	Tags      []string      `json:"tags"`
	Decisions []string      `json:"decisions"`
	Facts     []string      `json:"facts"`
	Claims    []parsedClaim `json:"claims"`
}

type parsedClaim struct {
	Type       string   `json:"type"`
	Text       string   `json:"text"`
	Confidence string   `json:"confidence"`
	Scope      string   `json:"scope"`
	Triggers   []string `json:"triggers"`
	Key        string   `json:"key"`
	Entities   []string `json:"entities"`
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
			update, claims, ok := distillNotesWithLLM(ctx, learnCfg, notesDir, slug, workDir, memory, excerpt, privacy)
			if !ok {
				// Deterministic fallback learns operational notes only.
				// It must not fabricate personal claims from summary prose.
				update = extractDeterministicMemoryNotes(memory, workDir)
				claims = nil
			}
			update.Privacy = privacy
			update.SessionID = sessionID
			writeLearnedClaims(sessionID, claims, privacy)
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

func distillNotesWithLLM(ctx context.Context, cfg llm.ProviderConfig, notesDir, slug, workDir, memory, excerpt, privacy string) (config.NoteUpdate, []parsedClaim, bool) {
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
		return config.NoteUpdate{}, nil, false
	}
	parsed, ok := parseLearnedNotes(out.String())
	if !ok {
		return config.NoteUpdate{}, nil, false
	}
	return config.NoteUpdate{
		About:     parsed.About,
		WorkDir:   workDir,
		Tags:      parsed.Tags,
		UpdatedAt: time.Now(),
		Decisions: parsed.Decisions,
		Facts:     parsed.Facts,
	}, parsed.Claims, true
}

// writeLearnedClaims stores extractor claims behind the type and
// confidence gates: invented types and low confidence are discarded, and
// one compaction writes at most four claims so a noisy fold cannot flood
// the store. Dedup lives in AddClaim.
func writeLearnedClaims(sessionID string, claims []parsedClaim, privacy string) {
	written := 0
	for _, pc := range claims {
		if written >= 4 {
			break
		}
		typ, ok := config.ClaimTypeFromName(pc.Type)
		if !ok {
			continue
		}
		conf := strings.ToLower(strings.TrimSpace(pc.Confidence))
		if conf != "high" && conf != "medium" {
			continue
		}
		_, isNew, err := config.AddClaim(config.ClaimsFile(), config.Claim{
			Type:       typ,
			Text:       pc.Text,
			Scope:      pc.Scope,
			Privacy:    privacy,
			SessionID:  sessionID,
			Source:     "compaction",
			Confidence: conf,
			Triggers:   pc.Triggers,
		})
		if err != nil {
			logger.Warn(fmt.Sprintf("compaction claim write failed: %v", err))
			continue
		}
		if isNew {
			written++
		}
	}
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
		if strings.HasPrefix(strings.ToLower(trimmed), "recorded (tool log") {
			inRecordedLog = true
			continue
		}
		if inRecordedLog {
			low := strings.ToLower(trimmed)
			if strings.HasSuffix(low, "(read)") || strings.HasSuffix(low, "(write)") || strings.HasSuffix(low, "(read, write)") || strings.Contains(low, "more recorded files elided") {
				continue
			}
			inRecordedLog = false
		}
		switch {
		case strings.HasPrefix(section, "objective"):
			if about == "" {
				about = trimmed
			}
		case strings.HasPrefix(section, "decisions"):
			decisions = append(decisions, trimmed)
		case strings.HasPrefix(section, "design lessons"), strings.HasPrefix(section, "errors & fixes"):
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
