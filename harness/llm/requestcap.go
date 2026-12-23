package llm

import (
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
)

// Request-size caps.
//
// Two ceilings keep one request inside the providers' body limits (the Nous
// edge rejects anything past 10MB with HTTP 413, which wedged a session whose
// history had accumulated enough inline screenshots): a per-item cap on tool
// output text, and an aggregate budget on the inline media a single request
// may carry. Both act at request-build time; the stored session keeps
// everything, so the record, compaction and recall are untouched.

// MaxRequestTextBytes is the largest tool output that may enter a request
// verbatim. A bigger one is replaced by a stub naming the size, and the model
// can re-read the source with an offset and limit when it needs a range.
const MaxRequestTextBytes = 1 << 20

// MaxRequestImageBytes is the total inline image budget for one request, in
// base64 bytes, with headroom under the 10MB provider body caps for the
// request's text and JSON overhead. Images beyond the budget are stubbed
// oldest-first, so the newest screenshots the model is working from stay
// visible.
const MaxRequestImageBytes = 6 << 20

// MediaPlan is the per-request decision for every image path the request
// mentions: inline the prepared bytes, replace them with a stub, or drop
// them. Built by PlanRequestMedia; a nil plan answers every lookup as a drop,
// which keeps the loaders' missing-file behavior for direct callers.
type MediaPlan map[string]mediaDecision

type mediaDecision struct {
	attachment *MediaAttachment
	stub       string
	drop       bool
}

// PlanRequestMedia loads every image the request mentions once and budgets
// the prepared bytes chronologically: earlier images keep their inline
// decision when a new image arrives, and only the newest overflow stubs.
// Newest-first allocation flipped an earlier image to a stub at its
// original position, rewriting the cached prefix from there.
//
// The stub is a text part rather than silence, so the model is told its image
// did not arrive instead of re-reading a file that will stub again. A path
// that cannot be served at all (a missing file, an unknown type) stays a
// drop, the loaders' existing behavior; only a file over the
// single-attachment inline limit becomes a stub, so the model learns that
// ceiling exists.
func PlanRequestMedia(items []Item) MediaPlan {
	return planRequestMedia(items, MaxRequestImageBytes)
}

func planRequestMedia(items []Item, budget int) MediaPlan {
	var ordered []string
	seen := map[string]bool{}
	for _, item := range items {
		for _, path := range item.Images {
			if seen[path] || IsMissingImage(path) {
				continue
			}
			seen[path] = true
			ordered = append(ordered, path)
		}
	}
	if len(ordered) == 0 {
		return nil
	}
	plan := make(MediaPlan, len(ordered))
	for i := 0; i < len(ordered); i++ {
		path := ordered[i]
		attachment, err := LoadMediaAttachment(path)
		var tooLarge *MediaTooLargeError
		switch {
		case errors.As(err, &tooLarge):
			plan[path] = mediaDecision{stub: fmt.Sprintf(
				"[image %s omitted: %s exceeds the inline limit]",
				filepath.Base(path), HumanBytes(tooLarge.Size))}
		case err != nil:
			plan[path] = mediaDecision{drop: true}
		case base64Len(len(attachment.Data)) > budget:
			plan[path] = mediaDecision{stub: fmt.Sprintf(
				"[image %s omitted: request image budget reached]",
				attachment.OriginalName)}
		default:
			budget -= base64Len(len(attachment.Data))
			plan[path] = mediaDecision{attachment: attachment}
		}
	}
	return plan
}

// AttachmentFor returns the prepared attachment for a path the plan keeps.
func (p MediaPlan) AttachmentFor(path string) (*MediaAttachment, bool) {
	if p == nil {
		return nil, false
	}
	d, ok := p[path]
	return d.attachment, ok && d.attachment != nil
}

// StubFor returns the replacement text for a path the plan stubbed, "" when
// the path was not stubbed.
func (p MediaPlan) StubFor(path string) string {
	if p == nil {
		return ""
	}
	return p[path].stub
}

func base64Len(n int) int { return base64.StdEncoding.EncodedLen(n) }

// CapOversizedOutputs returns the items with any tool result whose output
// exceeds MaxRequestTextBytes replaced by a stub. User and assistant text is
// never touched, and the input slice is left alone: the session record keeps
// the full output for compaction and recall.
//
// The first request that stubs a previously-sent output pays a one-time
// prefix reprocess from that item onward; later requests are prefix-stable
// again. That is the same trade the image budget makes, and far cheaper than
// a body the provider refuses outright.
func CapOversizedOutputs(items []Item) []Item {
	oversized := false
	for i := range items {
		if isToolText(items[i]) && len(items[i].Output) > MaxRequestTextBytes {
			oversized = true
			break
		}
	}
	if !oversized {
		return items
	}
	out := make([]Item, len(items))
	copy(out, items)
	for i := range out {
		if !isToolText(out[i]) || len(out[i].Output) <= MaxRequestTextBytes {
			continue
		}
		out[i].Output = fmt.Sprintf(
			"[output omitted: %s exceeds the %s request limit. Re-read the source with an offset and limit if you need a specific range.]",
			HumanBytes(len(items[i].Output)), HumanBytes(MaxRequestTextBytes))
	}
	return out
}

func isToolText(item Item) bool {
	return item.Kind == "text" && item.Role == RoleTool
}
