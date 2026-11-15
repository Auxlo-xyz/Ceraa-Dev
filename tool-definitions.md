# LLM-Facing Serialized Tool Definition

The production LLM interface exposes one native `run` function. The active inner tool registry is described to the model through the compact system-prompt catalog.

## Serialized `tools` array

```json
[
  {
    "function": {
      "description": "Invoke an available tool with JSON arguments.",
      "name": "run",
      "parameters": {
        "properties": {
          "arguments": {
            "additionalProperties": true,
            "description": "Arguments for the selected tool.",
            "type": "object"
          },
          "tool": {
            "description": "The registered tool name.",
            "type": "string"
          }
        },
        "required": [
          "tool",
          "arguments"
        ],
        "type": "object"
      }
    },
    "type": "function"
  }
]
```

## Compact catalog

```text
<tool-catalog>
Use the run tool for every tool action. Do not call unavailable names.
- bash(command): Execute a bash command and return the combined stdout/stderr output.
- command_catalog(query): List available slash commands and their descriptions.
- glob(pattern): Glob a file pattern and return matched paths.
- grep(pattern): Search for a pattern in files using ripgrep.
- mcp_catalog(query): List configured MCP servers and their tools.
- question(question): Ask user a question with options.
- read(path): Read file contents or list a directory's entries. An image file is attached to the model natively, as the image itself rather than a transcription of it.
- skills_catalog(): List available skills.
- goal tools: `create_goal`, `get_goal`, and `update_goal` manage current plans.
- `todowrite`: hidden replay-compatibility adapter only; not offered to new model runs.

- webfetch(url): Fetch content from an HTTP or HTTPS URL.
- websearch(query): Search the web using Exa or Parallel.
- write(path, content): Create or overwrite a file.
</tool-catalog>
```

Optional arguments are resolved by the existing inner tool implementation and are not required in the compact catalog.
