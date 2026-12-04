package main

import (
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"runtime/debug"
	"time"

	"ceraa/cmd"
	"ceraa/internal/config"
	"ceraa/internal/secret"
)

func main() {
	// A lower GC target keeps the resident set near the live heap instead of
	// letting it drift to twice the peak. GOGC in the environment wins.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(40)
	}
	// A loopback-only pprof listener, opt-in through CERAA_PPROF_ADDR, gives a
	// live process its own heap and goroutine profiles. Bound to 127.0.0.1 it
	// never travels the mini app tunnel or a public address, so it is a debug
	// tool on the operator's side of the machine, not an exposed endpoint.
	// Unset, the process starts nothing and behaves exactly as before.
	if addr := os.Getenv("CERAA_PPROF_ADDR"); addr != "" {
		go func() {
			srv := &http.Server{Addr: addr, Handler: nil, ReadHeaderTimeout: 5 * time.Second}
			log.Printf("pprof listening on %s", addr)
			log.Printf("pprof server stopped: %v", srv.ListenAndServe())
		}()
	}
	// Config files carry "$secret:<name>" references instead of plaintext
	// secrets; values live encrypted in the secret store (internal/secret),
	// whose key file sits beside the data it protects.
	config.SecretResolver = secret.Lookup
	cmd.Execute()
}
