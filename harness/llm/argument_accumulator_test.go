package llm

import "testing"

// Delta fragments append, cumulative resends replace, equal resends
// are no-ops: the builder must preserve mergeStreamedArguments
// semantics exactly.
func TestArgumentAccumulatorShapes(t *testing.T) {
	var acc argumentAccumulator
	steps := []struct{ in, want string }{
		{`{"path":`, `{"path":`},
		{`"a.go"`, `{"path":"a.go"`},
		{`{"path":"a.go"`, `{"path":"a.go"`},               // equal resend
		{`{"path":"a.go","x":1}`, `{"path":"a.go","x":1}`}, // cumulative resend
		{``, `{"path":"a.go","x":1}`},                      // empty delta
	}
	for _, step := range steps {
		if got := acc.merge(step.in); got != step.want {
			t.Fatalf("merge(%q) = %q, want %q", step.in, got, step.want)
		}
	}
}

func TestMergeStreamedToolCallsCumulativeAndDelta(t *testing.T) {
	dst := MergeStreamedToolCalls(nil, []StreamedToolCall{{ID: "c1", Name: "read", Arguments: `{"pa`}})
	dst = MergeStreamedToolCalls(dst, []StreamedToolCall{{ID: "c1", Arguments: `{"path":"a",`}})
	if dst[0].Arguments != `{"path":"a",` {
		t.Fatalf("cumulative merge = %q", dst[0].Arguments)
	}
	dst = MergeStreamedToolCalls(dst, []StreamedToolCall{{ID: "c1", Arguments: `"x":2}`}})
	if dst[0].Arguments != `{"path":"a","x":2}` {
		t.Fatalf("delta merge = %q", dst[0].Arguments)
	}
}
