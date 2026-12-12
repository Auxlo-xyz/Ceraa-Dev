package sessionnamer

import (
	"ceraa/internal/envs"
	"context"
	"fmt"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/redact"
	"ceraa/harness/sessionstore"
	"ceraa/internal/textutil"
)

const (
	// The native API is the default surface: a thought signature is a
	// first-class field there, while the OpenAI-compatibility path carries it in a
	// non-standard field that has to be reshaped as Google changes it.
	DefaultAPIURL = "https://generativelanguage.googleapis.com/v1beta"
	DefaultModel  = "gemini-3.5-flash-lite"
)

type Config struct {
	APIURL string
	APIKey string
	Model  string
}

func DefaultConfig() Config {
	apiKey := envs.GetWith("CERAA_TITLE_API_KEY", "GEMINI_API_KEY")
	apiURL := envs.Get("TITLE_API_URL")
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	model := envs.Get("TITLE_MODEL")
	if model == "" {
		model = DefaultModel
	}
	return Config{APIURL: apiURL, APIKey: apiKey, Model: model}
}

func Generate(ctx context.Context, cfg Config, sess *sessionstore.Session) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("session is nil")
	}
	if cfg.APIKey == "" {
		return "", fmt.Errorf("Gemini API key is not configured")
	}
	if cfg.APIURL == "" {
		cfg.APIURL = DefaultAPIURL
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	userText, assistantText := conversationExcerpt(sess)
	if userText == "" {
		return "", fmt.Errorf("session has no user message")
	}
	userPrompt := "User request:\n" + userText
	if assistantText != "" {
		userPrompt += "\n\nAssistant context:\n" + assistantText
	}
	provider := llm.FromProvider(cfg.APIURL, cfg.APIKey, cfg.Model)
	provider.Timeout = 20 * time.Second
	var title strings.Builder
	err := llm.New(provider).Stream(ctx, llm.StreamRequest{
		Messages: []llm.Item{
			{Kind: "text", Role: llm.RoleSystem, Text: "Create a concise, descriptive title for this coding session. Use 2-6 words, no quotation marks, no punctuation at the end, and return only the title."},
			{Kind: "text", Role: llm.RoleUser, Text: userPrompt},
		},
		MaxTokens: 24,
	}, func(response llm.ProviderResponse) {
		if response.Content != "" {
			title.WriteString(response.Content)
		}
	})
	if err != nil {
		return "", err
	}
	result := cleanTitle(title.String())
	if result == "" {
		return "", fmt.Errorf("Gemini returned an empty title")
	}
	return result, nil
}

func HasMeaningfulPrompt(sess *sessionstore.Session) bool {
	user, _ := conversationExcerpt(sess)
	user = strings.TrimSpace(user)
	return len([]rune(user)) >= 12 || len(strings.Fields(user)) >= 3
}

func Fallback(sess *sessionstore.Session) string {
	if sess == nil {
		return "Untitled session"
	}
	return sess.DisplayTitle()
}

func conversationExcerpt(sess *sessionstore.Session) (string, string) {
	var user, assistant strings.Builder
	for _, message := range sess.Messages {
		if user.Len() == 0 && message.Role == llm.RoleUser && strings.TrimSpace(message.Content) != "" {
			// Injected context rides above the operator's words; naming a
			// session after <related-memory> machinery says nothing about it.
			text := strings.TrimSpace(stripInjectedBlocks(redact.SecretsInText(message.Content)))
			if strings.HasPrefix(text, "[goal continuation]") || text == "" {
				continue
			}
			user.WriteString(text)
		}
		if assistant.Len() == 0 && message.Role == llm.RoleAssistant && strings.TrimSpace(message.Content) != "" {
			assistant.WriteString(redact.SecretsInText(message.Content))
		}
		if user.Len() > 0 && assistant.Len() > 0 {
			break
		}
	}
	return truncate(strings.TrimSpace(user.String()), 1200), truncate(strings.TrimSpace(assistant.String()), 700)
}

// stripInjectedBlocks removes harness-injected wrapper blocks (related
// memories, checkpoints, user/system notes) from a message, leaving what the
// operator actually typed.
func stripInjectedBlocks(text string) string {
	for _, pair := range [][2]string{
		{"<related-memory>", "</related-memory>"},
		{"<conversation-checkpoint>", "</conversation-checkpoint>"},
		{"<user>", "</user>"},
		{"<system note>", "</system note>"},
	} {
		for {
			i := strings.Index(text, pair[0])
			if i < 0 {
				break
			}
			j := strings.Index(text[i:], pair[1])
			if j < 0 {
				break
			}
			text = text[:i] + text[i+j+len(pair[1]):]
		}
	}
	return text
}

func cleanTitle(value string) string {
	value = strings.TrimSpace(value)
	value = strings.Trim(value, "`\"' ")
	value = strings.Join(strings.Fields(value), " ")
	value = strings.TrimRight(value, ".,:;")
	return truncate(value, 56)
}

func truncate(value string, limit int) string {
	return textutil.TruncateRunes(value, limit, "...")
}
