package llm

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSubscriptionModelsAreLiveOnly(t *testing.T) {
	ClearRefreshedModels()
	defer ClearRefreshedModels()
	for _, subscription := range []string{CodexSubscription, HermesSubscription, XAISubscription, MiniMaxSubscription, ClineSubscription, DeepSeekSubscription, ClaudeSubscription, GeminiSubscription, WorkBuddySubscription, OpenCodeSubscription} {
		if models := SubscriptionModels(subscription); len(models) != 0 {
			t.Errorf("%s returned baked models %v without a live list", subscription, models)
		}
	}
	SetRefreshedModels(XAISubscription, []string{"live-a", "live-b"}, time.Now())
	if !IsSubscriptionModel(XAISubscription, " LIVE-A ") {
		t.Error("live model rejected")
	}
	if IsSubscriptionModel(XAISubscription, "other") || IsSubscriptionModel("not-a-provider", "live-a") {
		t.Error("non-live model accepted")
	}
	first := SubscriptionModels(XAISubscription)
	first[0] = "mutated"
	if SubscriptionModels(XAISubscription)[0] == "mutated" {
		t.Error("live list mutated through returned slice")
	}
}

// Production provider configuration must not regain baked model lists,
// default models, or the removed Nemotron/Nvidia ids. Capability-prefix
// tables (media support, transport routing) are not model lists and are not
// scanned for model names; the symbols below are the list/default shapes.
func TestNoHardcodedNemotronOrNvidiaModels(t *testing.T) {
	roots := []string{".", "../../internal/telegram", "../../internal/miniapp/assets/index.html", "../../internal/config", "../../internal/modelrefresh", "../../internal/opencodeauth"}
	banned := regexp.MustCompile(`(?i)nemotron|nvidia|BakedSubscriptionModels|Default[A-Za-z]+Model|OpenCodePublicFreeModels`)
	for _, root := range roots {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				if info.Name() == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, "_test.go") || !(strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".html")) {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if match := banned.Find(data); match != nil {
				t.Errorf("%s still contains hardcoded model-list/default marker %q", path, match)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeepSeekSubscriptionWiringAgrees(t *testing.T) {
	if !IsSubscription(DeepSeekSubscription) {
		t.Error("deepseek is not counted as a subscription")
	}
	if DeepSeekBaseURL == "" || DeepSeekMessagesAuth != MessagesAuthDsh {
		t.Error("DeepSeek endpoint/auth wiring is empty or wrong")
	}
	if DeepSeekContextWindow("configured-model") != 0 {
		t.Error("context window must come from catalog/config, not a baked model table")
	}
}
