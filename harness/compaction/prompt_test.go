package compaction

import (
	"fmt"
	"strings"
	"testing"
)

// A fold was refused twice on 2026-10-12 with `the memory is missing the
// "Handoff" heading`, each time after paying for a ~210k-token memory write.
// These pin the prompt and the repair instruction that answer that.

func TestTheTemplateSaysEveryHeadingIsRequired(t *testing.T) {
	if !strings.Contains(memoryTemplate, "Every heading below is required. Reproduce each one exactly as written, in this order") {
		t.Error("the template does not state that the headings are required, so a memory writer that drops one is not told it failed")
	}
	if !strings.Contains(memoryTemplate, "A memory that misses a heading is rejected whole") {
		t.Error("the template does not say what happens to a memory that misses a heading")
	}
	for _, want := range []string{
		"Record what you need to remember from everything above.",
		"only this memory and the recent tail; write it as yourself, to yourself",
		"This is a working state document, not a short recap.",
		"Target 40,000 to 60,000 characters when the work warrants it.",
		"Distinguish current state from superseded state.",
		"Reply with the memory and nothing else: do not call a tool, do not continue the work, do not invent a result.",
	} {
		if !strings.Contains(memoryTemplate, want) {
			t.Errorf("the template is missing %q", want)
		}
	}
	// The depth target and the beefed headings are deliberate: the
	// working-state form carries continuity a short recap drops.
	for _, want := range []string{"Memory Harvest", "Verification State", "Superseded State", "Immediate State"} {
		if !strings.Contains(memoryTemplate, want) {
			t.Errorf("the template is missing %q", want)
		}
	}
}

// The preamble added to the template must not be read as a heading by
// requiredMemoryHeadings, which scrapes "## " lines out of the template itself.
// A sentence there would become another required section that no model can fill.
func TestTheTemplatePreambleAddsNoHeading(t *testing.T) {
	for _, heading := range requiredMemoryHeadings() {
		if words := len(strings.Fields(heading)); words > 4 {
			t.Errorf("required heading %q is %d words, which reads as prose scraped as a heading", heading, words)
		}
	}
}

// The repair instruction has to name the heading. Asking a model to work out
// which of twenty it got wrong is a second chance to get it wrong, and the
// validator already knows.
func TestTheRepairInstructionNamesTheHeadingThatWasMissing(t *testing.T) {
	failure := memoryMissing("Handoff")
	if failure == nil {
		t.Fatal("the fixture is a valid memory, so this test proves nothing")
	}
	instruction := compactionInstruction(2, failure, "")
	if !strings.Contains(instruction, `"Handoff"`) {
		t.Errorf("the repair instruction does not name the missing heading: %q", instruction)
	}
	if !strings.Contains(instruction, "That last reply could not be used") {
		t.Error("the repair instruction does not say the previous reply could not be used")
	}
}

// The first attempt must not claim anything was rejected. There was nothing
// rejected, and a model told it had already failed writes defensively.
func TestTheFirstAttemptCarriesNoRepairNote(t *testing.T) {
	first := compactionInstruction(1, nil, "")
	if strings.Contains(first, "That last reply") {
		t.Errorf("the first attempt is carrying a repair note: %q", first)
	}
}

// A failure the validator could not describe must still produce an instruction
// that repairs something, rather than an empty sentence.
func TestTheRepairInstructionFallsBackWhenThereIsNoReason(t *testing.T) {
	instruction := compactionInstruction(2, nil, "")
	if !strings.Contains(instruction, "not in the shape asked for") {
		t.Errorf("no reason given and no fallback either: %q", instruction)
	}
}

// memoryMissing builds a memory that satisfies every rule except one heading,
// so the error the repair instruction carries is the validator's own rather than
// one written by hand. The section bodies are long enough to clear
// minMemoryChars, so the heading is the only thing wrong with it.
func memoryMissing(heading string) error {
	var b strings.Builder
	for _, h := range requiredMemoryHeadings() {
		if strings.EqualFold(h, heading) {
			continue
		}
		fmt.Fprintf(&b, "## %s\nSomething durable worth carrying forward in this section.\n\n", h)
	}
	return validateMemory(b.String(), "")
}

// The template's shape is a contract. A heading added anywhere but the middle
// moves the first or last, which is what this pins; a heading removed from the
// middle leaves the edges alone and is caught by the exact-list test beside it.
//
// Adding a required heading does not invalidate memories already on disk:
// validateMemory runs only on the memory writer's fresh reply, never on a stored
// checkpoint, so an old-format memory keeps being read as one.
func TestTheHeadingsAreUnchangedByHardening(t *testing.T) {
	got := requiredMemoryHeadings()
	if len(got) != 20 {
		t.Fatalf("the template now yields %d headings, want 20: %v", len(got), got)
	}
	if got[0] != "Immediate State" || got[19] != "Memory Harvest" {
		t.Errorf("the first and last headings moved: %q ... %q", got[0], got[19])
	}
}
