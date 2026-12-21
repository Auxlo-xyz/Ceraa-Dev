package telegram

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"ceraa/harness/sessionnamer"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/secret"
	"ceraa/internal/sessiondelete"
)

var titleJobs sync.Map
var pendingSessionAction sync.Map
var pendingTitleSetting sync.Map

type sessionAction struct {
	ID     string
	Action string
}

// titleNeedsRefresh reports whether a stored title starts with an injected
// block. Those were produced before the namer stripped the blocks, and an old
// session keeps its title until something renames it.
func titleNeedsRefresh(title string) bool {
	t := strings.TrimSpace(title)
	return strings.HasPrefix(t, "<related-memory>") || strings.HasPrefix(t, "<recent-sessions>")
}

// sweepInjectedTitles renames the sessions left with an injected-block title,
// one at a time to stay gentle with the title model.
func sweepInjectedTitles() {
	store, err := configuredStore()
	if err != nil {
		return
	}
	ids, err := store.List()
	if err != nil {
		return
	}
	for _, id := range ids {
		sess, err := store.Load(id)
		if err != nil || !titleNeedsRefresh(sess.Title) {
			continue
		}
		if _, err := generateSessionTitle(id, false); err != nil {
			continue
		}
		time.Sleep(2 * time.Second)
	}
}

func scheduleSessionTitle(sessionID string) {
	if sessionID == "" || sessionID == "inbox" {
		return
	}
	if _, loaded := titleJobs.LoadOrStore(sessionID, true); loaded {
		return
	}
	go func() {
		defer titleJobs.Delete(sessionID)
		_, _ = generateSessionTitle(sessionID, false)
	}()
}

func generateSessionTitle(sessionID string, force bool) (string, error) {
	store, err := configuredStore()
	if err != nil {
		return "", err
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		return "", err
	}
	if !sessionnamer.HasMeaningfulPrompt(sess) && !force {
		return sess.DisplayTitle(), nil
	}
	if !force && sess.Title != "" && !titleNeedsRefresh(sess.Title) {
		if sess.TitleSource != "fallback" || sess.TitleAttempts >= 3 {
			return sess.Title, nil
		}
		if !sess.TitleLastAttempt.IsZero() && time.Since(sess.TitleLastAttempt) < 10*time.Minute {
			return sess.Title, nil
		}
	}
	cfg := titleConfig()
	title, generateErr := sessionnamer.Generate(context.Background(), cfg, sess)
	source := "gemini"
	if generateErr != nil {
		if !force {
			title = sessionnamer.Fallback(sess)
			source = "fallback"
		} else {
			return "", generateErr
		}
	}
	if titleNeedsRefresh(title) {
		title = sessionnamer.Fallback(sess)
		source = "fallback"
	}
	if title == "" {
		return "", fmt.Errorf("session has no usable title")
	}
	err = store.Update(sessionID, func(current *sessionstore.Session) error {
		if len(current.Messages) == 0 {
			return fmt.Errorf("session no longer exists")
		}
		if current.Title != "" && !force && !titleNeedsRefresh(current.Title) && (current.TitleSource != "fallback" || current.TitleAttempts >= 3) {
			return nil
		}
		current.Title = title
		current.TitleSource = source
		current.TitleGeneratedAt = time.Now()
		current.TitleLastAttempt = time.Now()
		current.TitleAttempts++
		return nil
	})
	if err != nil {
		return "", err
	}
	return title, nil
}

func titleConfig() sessionnamer.Config {
	cfg := sessionnamer.DefaultConfig()
	if appConfig, err := config.Load(); err == nil && appConfig != nil {
		if appConfig.TitleAPIURL != "" {
			cfg.APIURL = appConfig.TitleAPIURL
		}
		if appConfig.TitleModel != "" {
			cfg.Model = appConfig.TitleModel
		}
	}
	if cfg.APIKey == "" {
		for _, name := range []string{"gemini_title", "gemini"} {
			if value, err := secret.Get(name); err == nil && value != "" {
				cfg.APIKey = value
				break
			}
		}
	}
	return cfg
}

func saveTitleModel(model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("model cannot be empty")
	}
	// Through the Store: the old load-then-save raced menu writes and
	// persisted whatever env overrides Load had applied.
	return config.NewStore().Update(func(cfg *config.Config) error {
		cfg.TitleModel = model
		return nil
	})
}

func saveTitleKey(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("API key cannot be empty")
	}
	return secret.Set("gemini_title", value)
}

func testTitleModel() (string, error) {
	cfg := titleConfig()
	return sessionnamer.Generate(context.Background(), cfg, &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: "user", Content: "Plan a small API migration"},
		{Role: "assistant", Content: "I will inspect the project first."},
	}})
}

func renameSession(sessionID, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("title cannot be empty")
	}
	if len([]rune(title)) > 56 {
		return fmt.Errorf("title must be 56 characters or fewer")
	}
	store, err := configuredStore()
	if err != nil {
		return err
	}
	return store.Update(sessionID, func(sess *sessionstore.Session) error {
		sess.Title = title
		sess.TitleSource = "manual"
		sess.TitleGeneratedAt = time.Now()
		sess.TitleLastAttempt = time.Now()
		sess.TitleAttempts = 0
		return nil
	})
}

// deleteSession cascade-deletes a session and everything derived from
// it: memory, claims, notes, goal, child sessions, jobs, snapshots.
// Telegram, the mini app, and the CLI socket path all land here, so
// delete means the same thing on every surface.
func deleteSession(sessionID string) error {
	_, err := cascadeDeleteSession(sessionID)
	return err
}

func cascadeDeleteSession(sessionID string) ([]string, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	store, err := configuredStore()
	if err != nil {
		return nil, err
	}
	deleted, err := sessiondelete.Delete(sessiondelete.Options{
		Store:         store,
		SchedulerFile: cfg.SchedulerFile,
	}, sessionID)
	if err != nil {
		return nil, err
	}
	if err := defaultState.forgetSessions(deleted); err != nil {
		return deleted, err
	}
	return deleted, nil
}

func init() {
	sessionstore.RegisterCascadeDelete(cascadeDeleteSession)
}
