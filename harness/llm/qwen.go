package llm

// QwenBaseURL is the OpenAI-compatible endpoint Qwen's own client drives with
// a subscription OAuth token (Qwen Code, packages/core/src/qwen/oauth-config.ts):
// chat completions over api.qwen.ai with the Bearer token the device grant
// returns. There is no signing layer: the token is the credential.
const QwenBaseURL = "https://api.qwen.ai/compatible-mode/v1"

// QwenSubscription identifies a Qwen subscription profile.
const QwenSubscription = "qwen"

// DefaultQwenModel is the model Qwen Code's subscription path drives by
// default.
const DefaultQwenModel = "qwen3.8-max"

// QwenModels are the models the subscription account serves. Established from
// Qwen's own sources, not guessed: qwen3.8-max is what Qwen Code's
// subscription path sends, and qwen3-coder-plus is in Qwen's model catalogue
// with the same 1M window the client budgets for the subscription.
var QwenModels = []string{
	"qwen3.8-max",
	"qwen3-coder-plus",
}

// IsQwenModel reports whether a model id is one the subscription serves.
func IsQwenModel(model string) bool {
	for _, m := range QwenModels {
		if m == model {
			return true
		}
	}
	return false
}
