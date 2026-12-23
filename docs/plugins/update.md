# Update Plugin (`s0lite/update`)

The Update plugin checks for newer `s0lite` releases and installs verified binary updates atomically via `/update`.

## Architecture

- **Package:** `internal/plugins/update` (`update.go`, `update_install.go`)
- **Plugin ID:** `s0lite/update`
- **Hooks:** Registers lifecycle, notes, and key hooks.
- **Check Flow:** On the first interactive session start (`input.Asking() == true`), non-blockingly checks `releases/latest/download/release.json`. If a newer version exists, shows `▲ Update available: v<this> -> v<new>, run /update (F8 dismiss)`.
- **Integrity:** `/update` verifies the 64-char hex SHA-256 checksum in constant time, writes a temporary file (`0755`, `Sync` + `Close`), replaces the binary atomically via `os.Rename`, and reloads.
- **Lifecycle:** Managed by `updateExt.Stop()` on shutdown.

## Usage

- `/update` — checks for available updates and triggers installation when confirmed.
- `F8` — dismisses the update notification banner.

## Setup & Configuration

- **Default State:** Plugin is registered and enabled by default; automatic release checks default to `"on"` for installed release binaries.
- **`update` key in `config.json`:** `"on"` (default for installed release binaries) or `"off"` (disables automatic background checks while keeping the plugin/command registered).
- **Version ldflags:** Local builds should set `-X github.com/Sternrassler/s0lite/internal/core.Version=<ver>` (handled automatically by `scripts/build-local.sh`) so update detection works accurately.
- **Disabling completely:** Add `"s0lite/update"` to `plugins.disabled` in `<S0LITE_HOME>/config/.s0lite/config.json`.
