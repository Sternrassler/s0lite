# Image Plugin (`s0lite/image`)

The Image plugin handles local image inspection and attachment forwarding for multimodal models.

## Architecture

- **Package:** `internal/plugins/image` (`image.go`, `refused.go`)
- **Plugin ID:** `s0lite/image`
- **Safety:** Tracks refused image operations explicitly (`refused.go`) so unsupported or rejected images fail visibly rather than silently dropping content.

## Usage

- Invoke `s0lite image <absolute-path>` to inspect an image from within a session or terminal workflow.

## Setup & Configuration

- **Default State:** Enabled as a bundled plugin.
- **Requirements:** Active model/provider must support image inputs.
- **Disabling:** Add `"s0lite/image"` to `plugins.disabled` in `config.json`.
