# Pipe Plugin (`s0lite/pipe`)

The Pipe plugin enables non-interactive stdin/stdout execution so `s0lite` can be composed in shell pipelines and scripts.

## Architecture

- **Package:** `internal/plugins/pipe`
- **Plugin ID:** `s0lite/pipe`
- **Integration:** Detects non-interactive input/output streams and runs the agent turn without launching the interactive terminal UI.

## Usage

- Pipe a prompt directly into `s0lite`:

```bash
echo "Summarize git diff" | s0lite
```

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Disabling:** Add `"s0lite/pipe"` to `plugins.disabled` in `config.json`.
