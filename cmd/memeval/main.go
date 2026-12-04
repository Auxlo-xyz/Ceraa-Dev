// Command memeval scores the related-memory block against recorded sessions.
// It reads the session store, pairs every block with the recall and read
// calls that followed it, and prints the aggregate report.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"ceraa/harness/memeval"
	"ceraa/harness/sessionstore"
	"ceraa/internal/paths"
)

func main() {
	dir := flag.String("dir", filepath.Join(paths.DataDir(), "sessions"), "session store directory")
	flag.Parse()

	store, err := sessionstore.New(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "memeval:", err)
		os.Exit(1)
	}
	ids, err := store.List()
	if err != nil {
		fmt.Fprintln(os.Stderr, "memeval:", err)
		os.Exit(1)
	}
	sessions := make([]memeval.Session, 0, len(ids))
	for _, id := range ids {
		sess, err := store.Load(id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "memeval: skip %s: %v\n", id, err)
			continue
		}
		sessions = append(sessions, toEval(sess))
	}
	fmt.Print(memeval.Evaluate(sessions))
}

// toEval narrows a stored session to what the evaluator reads.
func toEval(sess *sessionstore.Session) memeval.Session {
	out := memeval.Session{ID: sess.ID, Messages: make([]memeval.Message, 0, len(sess.Messages))}
	for _, m := range sess.Messages {
		msg := memeval.Message{Role: string(m.Role), Content: m.Content}
		for _, call := range m.AllToolCalls() {
			msg.ToolCalls = append(msg.ToolCalls, memeval.ToolCall{Name: call.Name, Args: call.Args})
		}
		out.Messages = append(out.Messages, msg)
	}
	return out
}
