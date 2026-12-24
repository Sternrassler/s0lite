# Voice Plugin (`s0lite/voice`)

The Voice plugin enables local push-to-talk voice dictation in interactive sessions by recording audio via `ffmpeg` and transcribing it through a local Whisper HTTP server.

> Server setup & tray applet: [`docs/voice-server.md`](../voice-server.md) · Applet script: `scripts/s0lite-voice-applet.py`

## Architecture

- **Package:** `internal/plugins/voice` (`voice.go`, `voice_hooks.go`, `voice_recorder.go`)
- **Plugin ID:** `s0lite/voice`
- **Pipeline:** `ffmpeg` captures PCM audio (`16000 Hz`, mono) → streams to the configured Whisper HTTP endpoint → inserts finalized text (`beam=3`) into the input box without immediately submitting (`400 ms` Enter guard).
- **Lifecycle:** Managed by `voiceExt.Stop()` on shutdown to terminate active recordings cleanly.

## Usage

Inside the interactive prompt (outside `KeysOnly` dialogs and active turns):

- **`F5` (idle):** Saves the current draft, starts PCM recording (`16000 Hz`, mono), and streams transcription live into the input box.
- **`F5` or `Enter` (recording active):** Cleanly ends recording, finalizes with `beam=3`, and places the text into the input box without immediately submitting (`400 ms` Enter guard).
- **`Esc` or `Ctrl+C`:** Cancels recording/transcription and restores the previous draft.

Configuration errors are surfaced explicitly rather than failing silently.

## Setup & Configuration

- **Default State:** Enabled (`voice.enabled: true` in `internal/plugins/voice/voice.go`), but requires `ffmpeg` and a running local transcription server (see [`docs/voice-server.md`](../voice-server.md)).
- **`voice` keys in `config.json`:**
  - `voice.enabled` (default: `true`)
  - `voice.url` (default: `http://127.0.0.1:8178/transcribe`)
  - `voice.language` (default: `de`)
  - `voice.ffmpeg` (default: `/usr/bin/ffmpeg`)
  - `voice.inputFormat` (default: `pulse`)
  - `voice.device` (default: `default`)
  - `voice.maxSeconds` (default: `120`)
  - `voice.pollMs` (default: `650`)
- **Environment Overrides:** `S0LITE_VOICE_URL`, `S0LITE_VOICE_LANGUAGE`, `S0LITE_VOICE_DEVICE`, `S0LITE_VOICE_ENABLED` (`true`/`false`/`1`/`0`/`on`/`off`).
- **Disabling:** Set `voice.enabled: false` (or `S0LITE_VOICE_ENABLED=false`) or set `"plugins": { "s0lite/voice": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
