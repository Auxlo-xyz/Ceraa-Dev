package tool

import (
	"context"
	"strings"
	"testing"

	"ceraa/harness/operation"
)

type recordingReactor struct {
	calls  int
	target string
	emoji  string
}

func (f *recordingReactor) React(ctx context.Context, target, emoji string) (string, error) {
	f.calls++
	f.target, f.emoji = target, emoji
	return "reacted " + emoji, nil
}

func TestTgReactTranslate(t *testing.T) {
	tool := &TgReactTool{Reactor: &recordingReactor{}}

	spec, err := tool.Translate(map[string]any{"emoji": "🔥"})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if spec.Type != "tg_react" {
		t.Errorf("Type = %q, want tg_react", spec.Type)
	}
	if spec.Args["emoji"] != "🔥" {
		t.Errorf("emoji = %v, want 🔥", spec.Args["emoji"])
	}
	if spec.Args["target"] != ReactionTargetReply {
		t.Errorf("default target = %v, want reply", spec.Args["target"])
	}

	spec, err = tool.Translate(map[string]any{"emoji": " 🤔 ", "target": "SELF"})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if spec.Args["emoji"] != "🤔" {
		t.Errorf("emoji not trimmed: %v", spec.Args["emoji"])
	}
	if spec.Args["target"] != ReactionTargetSelf {
		t.Errorf("target = %v, want self", spec.Args["target"])
	}
}

func TestTgReactTranslateErrors(t *testing.T) {
	cases := map[string]map[string]any{
		"missing emoji":       {"target": "reply"},
		"blank emoji":         {"emoji": "   "},
		"unsupported emoji":   {"emoji": "🦄"},
		"unknown target":      {"emoji": "👍", "target": "user"},
		"reserved chat id":    {"emoji": "👍", "chat_id": 42},
		"reserved message id": {"emoji": "👍", "message_id": 7},
	}
	for name, args := range cases {
		tool := &TgReactTool{Reactor: &recordingReactor{}}
		if _, err := tool.Translate(args); err == nil {
			t.Errorf("%s: want error, got none", name)
		}
	}

	tool := &TgReactTool{}
	if _, err := tool.Translate(map[string]any{"emoji": "👍"}); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Errorf("no reactor: want not-available error, got %v", err)
	}
}

func TestTgReactRunContext(t *testing.T) {
	reactor := &recordingReactor{}
	tool := &TgReactTool{Reactor: reactor}

	spec, err := tool.Translate(map[string]any{"emoji": "👏", "target": "self"})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	out, err := tool.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunContext: %v", err)
	}
	if out != "reacted 👏" {
		t.Errorf("output = %q, want reacted 👏", out)
	}
	if reactor.target != ReactionTargetSelf || reactor.emoji != "👏" {
		t.Errorf("reactor got target=%q emoji=%q", reactor.target, reactor.emoji)
	}

	// A hand-built spec is validated again, so the allowlist cannot be
	// bypassed by skipping Translate.
	bad := operation.Spec{Type: "tg_react", Args: map[string]any{"emoji": "🦄"}}
	if _, err := tool.RunContext(context.Background(), bad); err == nil {
		t.Error("bad emoji: want error, got none")
	}
	if reactor.calls != 1 {
		t.Errorf("reactor calls = %d, want 1", reactor.calls)
	}

	badTarget := operation.Spec{Type: "tg_react", Args: map[string]any{"emoji": "👍", "target": "nope"}}
	if _, err := tool.RunContext(context.Background(), badTarget); err == nil {
		t.Error("bad target: want error, got none")
	}

	tool = &TgReactTool{}
	if _, err := tool.RunContext(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Errorf("no reactor: want not-available error, got %v", err)
	}
}

func TestIsBotReactionEmoji(t *testing.T) {
	for _, emoji := range []string{"👍", "🔥", "❤", "👨‍💻"} {
		if !IsBotReactionEmoji(emoji) {
			t.Errorf("IsBotReactionEmoji(%q) = false, want true", emoji)
		}
	}
	for _, emoji := range []string{"", "  ", "ok", "👍🏻"} {
		if IsBotReactionEmoji(emoji) {
			t.Errorf("IsBotReactionEmoji(%q) = true, want false", emoji)
		}
	}
}

func TestTgReactTranslateResult(t *testing.T) {
	tool := &TgReactTool{}
	if got := tool.TranslateResult(operation.Operation{Output: "reacted 👍"}); got != "reacted 👍" {
		t.Errorf("result = %q", got)
	}
	if got := tool.TranslateResult(operation.Operation{Error: "boom"}); got != "Error: boom" {
		t.Errorf("error result = %q", got)
	}
}
