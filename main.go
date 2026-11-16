package main

import (
	"os"
	"runtime/debug"

	"ceraa/cmd"
)

func main() {
	// A lower GC target keeps the resident set near the live heap instead of
	// letting it drift to twice the peak. GOGC in the environment wins.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(40)
	}
	cmd.Execute()
}
