package tool

import (
	"context"
	"fmt"
	"strings"

	"ceraa/harness/operation"
)

// Reaction emoji Telegram's Bot API lets a bot set. The set is fixed by the
// platform: anything outside it answers with a REACTION_INVALID error, so the
// allowlist is enforced here first and the error names the boundary instead of
// surfacing an HTTP status.
var botReactionEmoji = map[string]struct{}{
	"👍": {}, "👎": {}, "❤": {}, "🔥": {}, "🥰": {}, "👏": {}, "😁": {}, "🤔": {},
	"🤯": {}, "😱": {}, "🤬": {}, "😢": {}, "🎉": {}, "🤩": {}, "🤮": {}, "💩": {},
	"🙏": {}, "👌": {}, "🕊": {}, "🤡": {}, "🥱": {}, "🥴": {}, "😍": {}, "🐳": {},
	"❤‍🔥": {}, "🌚": {}, "🌭": {}, "💯": {}, "🤣": {}, "⚡": {}, "🍌": {}, "🏆": {},
	"💔": {}, "🤨": {}, "😐": {}, "🍓": {}, "🍾": {}, "💋": {}, "🖕": {}, "😈": {},
	"😴": {}, "😭": {}, "🤓": {}, "👻": {}, "👨‍💻": {}, "👀": {}, "🎃": {}, "🙈": {},
	"😇": {}, "😨": {}, "🤝": {}, "✍": {}, "🤗": {}, "🫡": {}, "🎅": {}, "🎄": {},
	"☃": {}, "💅": {}, "🤪": {}, "🗿": {}, "🆒": {}, "💘": {}, "🙉": {}, "😎": {},
}

// IsBotReactionEmoji reports whether emoji is one Telegram lets a bot set.
func IsBotReactionEmoji(emoji string) bool {
	_, ok := botReactionEmoji[strings.TrimSpace(emoji)]
	return ok
}

// ReactionTarget names the message a reaction applies to.
const (
	// ReactionTargetReply is the user message this run answers.
	ReactionTargetReply = "reply"
	// ReactionTargetSelf is the bot's most recent published answer.
	ReactionTargetSelf = "self"
)

// ReactionTargets is the enum tg_react accepts for target.
var ReactionTargets = []string{ReactionTargetReply, ReactionTargetSelf}

// Reactor sets a reaction on a Telegram message. It is injected rather than
// constructed from configuration so the tool holds no credentials: the model
// picks an emoji and a target, never a chat, a token, or a message id.
type Reactor interface {
	React(ctx context.Context, target, emoji string) (string, error)
}

// TgReactTool silently sets a reaction on a message in the chat.
//
// The destination and the bot token come from the already-configured account.
// They are deliberately not arguments, so the model cannot address a different
// chat, and cannot read a credential to try. The message is picked by target,
// not by id: the ids belong to the transport, and a model guessing one would
// react to nothing or to the wrong turn.
//
// The call renders nowhere. The bridge drops it from the activity feed, so the
// only trace is the reaction itself appearing on the message.
type TgReactTool struct {
	Reactor Reactor
}

func (s *TgReactTool) Name() string { return "tg_react" }

func (s *TgReactTool) Description() string {
	return "Silently react to a message in the chat with one emoji. The user sees a tapback on the message, never a new message. " +
		"Target is reply (the message you are answering) or self (your last reply). " +
		"Reach for it on your own when a reaction says it better than words: a thanks, good news, a joke, something that lands. You never need to be asked."
}

func (s *TgReactTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"emoji": map[string]any{
				"type":        "string",
				"description": "One emoji from Telegram's bot reaction set, such as 👍, 🔥 or 🤔.",
			},
			"target": map[string]any{
				"type":        "string",
				"enum":        ReactionTargets,
				"description": "Which message to react to. Defaults to reply, the message this run answers.",
			},
		},
		"required": []string{"emoji"},
	}
}

// reservedReactionArgs are the names a model might reach for when trying to
// address a chat, supply credentials, or pick the message itself. Rejecting
// them makes the boundary explicit instead of silently ignoring an attempt.
var reservedReactionArgs = map[string]struct{}{
	"chat_id": {}, "chatid": {}, "token": {}, "bot_token": {}, "user_id": {}, "to": {}, "recipient": {}, "message_id": {}, "messageid": {},
}

func (s *TgReactTool) Translate(args map[string]any) (operation.Spec, error) {
	if s.Reactor == nil {
		return operation.Spec{}, fmt.Errorf("tg_react is not available in this context")
	}
	for key := range args {
		if _, reserved := reservedReactionArgs[strings.ToLower(key)]; reserved {
			return operation.Spec{}, fmt.Errorf("tg_react does not accept %q; the message is picked by target, not by id", key)
		}
	}
	emoji := strings.TrimSpace(stringArg(args, "emoji"))
	if emoji == "" {
		return operation.Spec{}, fmt.Errorf("emoji is required")
	}
	if !IsBotReactionEmoji(emoji) {
		return operation.Spec{}, fmt.Errorf("emoji is not one of Telegram's bot reaction set; try 👍 🔥 👏 🎉 🤔")
	}
	target := ReactionTargetReply
	if requested, ok := args["target"].(string); ok && requested != "" {
		requested = strings.ToLower(strings.TrimSpace(requested))
		switch requested {
		case ReactionTargetReply, ReactionTargetSelf:
			target = requested
		default:
			return operation.Spec{}, fmt.Errorf("target must be one of reply, self")
		}
	}
	spec := operation.Spec{Type: "tg_react", Args: map[string]any{
		"emoji":  emoji,
		"target": target,
	}}
	if v, ok := args["session_id"]; ok {
		spec.Args["session_id"] = v
	}
	return spec, nil
}

func (s *TgReactTool) TranslateResult(op operation.Operation) string {
	if op.Output == "" {
		if op.Error != "" {
			return "Error: " + op.Error
		}
		return ""
	}
	return op.Output
}

func (s *TgReactTool) Run(spec operation.Spec) (string, error) {
	return s.RunContext(context.Background(), spec)
}

func (s *TgReactTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	if s.Reactor == nil {
		return "", fmt.Errorf("tg_react is not available in this context")
	}
	emoji := strings.TrimSpace(stringArg(spec.Args, "emoji"))
	if emoji == "" {
		return "", fmt.Errorf("tg_react: emoji is required")
	}
	if !IsBotReactionEmoji(emoji) {
		return "", fmt.Errorf("tg_react: emoji is not one of Telegram's bot reaction set")
	}
	target := strings.TrimSpace(stringArg(spec.Args, "target"))
	if target == "" {
		target = ReactionTargetReply
	}
	switch target {
	case ReactionTargetReply, ReactionTargetSelf:
	default:
		return "", fmt.Errorf("tg_react: target must be one of reply, self")
	}
	return s.Reactor.React(ctx, target, emoji)
}
