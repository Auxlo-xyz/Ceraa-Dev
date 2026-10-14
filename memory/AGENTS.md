# Memory

Durable notes for the agent working in this repository. Read every turn, so an
edit here takes effect on the next request without a restart.

## The project

Ceraa is a Go-only coding agent: a coordinator, a tool registry, a set of
providers, and a Telegram front end. Single binary, no Node or Bun at runtime.

## What is settled

Decisions made deliberately. Do not relitigate these without new information.

- The system prompt lives only in `prompt/system.txt` and is read at startup. An
  edit needs a restart, not a rebuild. There is never a second copy, and it is
  never embedded in the binary.
- `bash` is the search and inspection tool. `glob`, `grep` and `ls` were removed
  as tools and the model was told so in the prompt. Do not reintroduce them as
  thin wrappers around shell calls.
- Provider-native APIs are preferred over OpenAI-compatibility shims.
- The Codex endpoint rejects `store: true`, `stream: false`, `temperature` and
  `max_output_tokens`. Those constraints are encoded as tests.
- The context budget comes from the model catalog, not a constant. A profile limit
  wins when it states one, because some limits are deliberately conservative.

## Traps that have already bitten

Each of these cost real time. They are here so they are not rediscovered.

- A test that resolves a path relative to the working directory will pass against
  a fallback and never touch the real file. Three separate tests did this.
- `kill -0` succeeds on a zombie, so polling it reports a dead process as alive.
  This produced a "signal ignored" statistic that was wrong 21 times out of 21.
- A large polling loop with no signal handler cannot be shut down cleanly; the
  child Chromium gets reparented and outlives the daemon.
- Editing a tool description invalidates the provider's cached prefix for every
  live session. Nothing logs that today.
- A guard test whose phrase list is too narrow passes against the mutation it was
  written to catch.

## Working preferences

- Verify with `gofmt`, `go vet ./...`, `go test ./...`, and `-race` on the
  packages touched.
- Mutation-check a new test: break the code on purpose and confirm the test fails.
  A test that has never failed is not evidence.
- Read the file before concluding anything about it.
- When a claim cannot be verified, say so and name what would verify it. Do not
  present an invented number as an established one.
