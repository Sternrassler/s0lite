# Transcript Plugin (`s0lite/transcript`)

The Transcript plugin adds timestamping and a live viewer for session transcripts.

## Architecture

- **Package:** `internal/plugins/transcript` (`transcript.go`)
- **Plugin ID:** `s0lite/transcript`
- **Hooks:** Registers timestamp and live-viewer hooks with the kernel hook registry.

## Usage

- `/transcript` — opens or inspects the current session transcript.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Disabling:** Add `"s0lite/transcript"` to `plugins.disabled` in `config.json`.
