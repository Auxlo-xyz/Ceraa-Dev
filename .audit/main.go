package main

import (
	"encoding/json"
	"fmt"
	"os"

	"ceraa/harness/sessionstore"
)

func main() {
	store, err := sessionstore.New("/workspace/ceraa/sessions")
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	ids, err := store.List()
	if err != nil {
		fmt.Fprintln(os.Stderr, "list:", err)
		os.Exit(1)
	}
	sessions := []any{}
	for _, id := range ids {
		sess, err := store.Load(id)
		if err != nil {
			fmt.Fprintln(os.Stderr, "load", id, ":", err)
			continue
		}
		runs := []any{}
		for _, r := range sess.Runs {
			runs = append(runs, map[string]any{
				"id": r.ID, "status": string(r.Status), "steps": r.Step,
				"requests": r.Requests, "usage": r.Usage, "cost": r.Cost,
				"created": r.CreatedAt, "model": r.PricingModel,
				"input_breakdown": r.InputBreakdown,
			})
		}
		ops := []any{}
		for _, op := range sess.Operations {
			args, _ := json.Marshal(op.Args)
			if len(args) > 400 {
				args = args[:400]
			}
			ops = append(ops, map[string]any{
				"run": op.RunID, "tool": op.Tool, "status": string(op.Status),
				"err": op.Error, "outlen": len(op.Output),
				"args": string(args),
			})
		}
		sessions = append(sessions, map[string]any{
			"id": sess.ID, "title": sess.Title, "runs": runs, "ops": ops,
			"messages": len(sess.Messages),
		})
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent(" ", " ")
	enc.Encode(map[string]any{"sessions": sessions})
}
