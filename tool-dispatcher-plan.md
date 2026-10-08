# Universal Tool Dispatcher Plan

## Goal

Expose one compact native tool to the LLM while keeping the existing tool implementations, permission system, operation manager, result redaction, cancellation, persistence, and Telegram callbacks.

The LLM will see one `run` function and a compact catalog in the system prompt. It will call `run` with an inner tool name and JSON arguments. The harness will dispatch the inner tool to the existing registry.

## LLM Contract

The only serialized tool definition sent to the provider will be equivalent to:

```json
{
  "type": "function",
  "function": {
    "name": "run",
    "description": "Invoke an available tool with JSON arguments.",
    "parameters": {
      "type": "object",
      "properties": {
        "tool": {
          "type": "string",
          "description": "The registered tool name."
        },
        "arguments": {
          "type": "object",
          "description": "Arguments for the selected tool.",
          "additionalProperties": true
        }
      },
      "required": ["tool", "arguments"]
    }
  }
}
```

The model will emit a normal native tool call such as:

```json
{"name":"run","arguments":{"tool":"read","arguments":{"path":"README.md"}}}
```

The model will not receive the full JSON schema for every individual tool.

## Compact Tool Catalog

The system prompt will receive a generated catalog containing only each tool name, a short purpose, and its required argument names. It will look like:

```text
<tool-catalog>
Use the run tool for every tool action. Do not call unavailable names.

- bash(command): execute a shell command
- read(path): read a file or directory
- write(path, content): write a file
- edit(path, content): edit a file
- glob(pattern): find paths
- grep(pattern, path): search file contents
- view_image(path): inspect an image
- webfetch(url, format, timeout): fetch a URL
- fts_search(query, path, limit): search the project index
- question(question, options, header): ask the user
- websearch(query, numResults, livecrawl, type, contextMaxCharacters): search the web
- skills_catalog(query): list skills
- command_catalog(query): list commands
- mcp_catalog(query): list MCP servers
- todowrite(todos): update session todos
</tool-catalog>
```

The catalog will be generated from the active registry so the skill tools are included only when enabled for the current user. Descriptions will be shortened and deterministic. The catalog must not contain credentials, provider URLs containing secrets, or implementation-only data.

## Dispatch Flow

1. `Runner.toolDefs()` will return one `run` tool definition instead of one definition per registry tool.
2. `prepareTools()` will recognize `call.Name == "run"`.
3. The outer arguments will be parsed and validated as `{tool, arguments}`.
4. The inner tool name will be looked up in the existing registry.
5. The inner arguments will be passed to the existing tool's `Translate()` method.
6. `workdir`, `session_id`, and `request_id` will be added exactly as they are for native tools.
7. The existing operation manager will execute the resulting operation spec.
8. The tool result will be returned through the existing durable result path.
9. The next LLM turn will receive the normal tool result associated with the original `run` call ID.

Invalid outer JSON, an unknown inner tool, missing required arguments, or invalid inner arguments will become explicit tool errors. They will not fall through to shell execution.

## Permission and Safety Boundaries

The dispatcher must authorize the inner tool, not the wrapper name.

- `NeedsAuthorization` receives the resolved inner name and inner arguments.
- `AuthorizeTool` receives the resolved inner name and inner arguments.
- Existing write/edit/delete/move/copy checks continue to apply.
- Existing bash command checks continue to apply to the inner `bash` command.
- Registry lookup is mandatory; the model cannot invoke arbitrary Go methods or operation types.
- Tool results must still pass through secret redaction before persistence and LLM feedback.
- Cancellation must cancel the delegated operation through the existing operation manager.
- The dispatcher must not execute commands directly from the Telegram callback or LLM text.

A universal dispatcher increases the importance of reviewing bash authorization. The current substring-based bash policy should be supplemented with tests for destructive commands, shell chaining, redirection, encoded payloads, and workspace escapes before enabling the mode broadly.

## Persistence and UI

- Assistant history will continue storing the provider-visible tool name `run` and the original outer arguments so the conversation remains replayable.
- `sessionstore.Operation.Tool` will store the resolved inner tool name for audit and authorization visibility.
- Telegram `OnToolStart` and `OnToolDone` callbacks will receive the resolved inner name and arguments, so the UI displays `Read file`, `Edit file`, or `Run command`, not a generic `run` label.
- The `/tools` menu will list the active registry tools independently of the LLM-facing definition.
- Existing `/read`, `/write`, `/bash`, and related command handlers will remain available through the Telegram control surface where currently implemented.

## Compatibility and Rollout

1. Make dispatcher mode the default LLM interface; do not add a native/dispatcher configuration switch.
2. Keep the existing registry and native tool implementations intact as the dispatch targets.
3. Add a startup log containing the active inner tool count and dispatcher contract.
4. Run the end-to-end agent scenarios against the dispatcher interface.
5. Compare request bytes, tool-call success rate, permission behavior, result correctness, and token usage against the recorded native baseline.
6. Treat the dispatcher as the native production interface once the end-to-end checks pass.
7. Retain the existing registry and translator code so rollback does not require restoring deleted implementations.

Old sessions containing native tool calls must remain readable. New dispatcher calls must not be confused with historical native calls during replay or compaction.

## Tests

- Dispatcher JSON schema serializes to one tool definition.
- Every active registry tool is represented in the compact catalog.
- Unknown inner tool names fail safely.
- Missing or malformed `arguments` fail safely.
- Valid calls dispatch to the correct existing tool.
- Inner tool names, not `run`, are used for permission checks.
- Existing operation IDs, cancellation, persistence, and result redaction continue to work.
- Telegram callbacks display the resolved tool name.
- Historical native tool calls are normalized to `run` before provider replay.
- Request byte accounting proves the dispatcher request is smaller than native mode.
- The compact catalog remains deterministic and free of secrets.

## Success Criteria

- The provider receives exactly one function definition in dispatcher mode.
- The full request is smaller than native mode for the same conversation.
- The model can invoke all active tools through `run`.
- Permissions, cancellation, redaction, persistence, and Telegram rendering remain equivalent to native mode.
- A failed or unknown inner tool produces a clear result and never executes arbitrary code.
- The existing native registry and translators remain available as internal dispatch targets.

## Expected Trade-offs

The dispatcher reduces serialized schema cost but removes provider-side autocomplete and per-tool schema validation from the model-facing call. The harness becomes responsible for resolving the inner tool and rejecting malformed arguments. The compact catalog still consumes prompt bytes, so the final savings must be measured from the complete serialized request body rather than estimated from tool definitions alone.

## Current Baseline

The current default registry has 14 tools. Its serialized `tools` array is approximately 5.3 KB, while the current system prompt is approximately 2.0 KB. Dispatcher mode should replace the 5.3 KB tool array with one small `run` definition plus a generated compact catalog. The exact saving depends on catalog length and the active user-specific registry.
