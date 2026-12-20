# Running the Local Voice Server in the Background

`s0lite/voice` captures audio locally via `ffmpeg` and sends it over HTTP to a local transcription server (default: `http://127.0.0.1:8178/transcribe`). This guide covers prerequisites, the API contract, and setup as a `systemd --user` background service on Linux.

---

## 1. System Prerequisites

- **`ffmpeg`** (default path `/usr/bin/ffmpeg`):
  ```bash
  sudo apt install -y ffmpeg   # Debian/Ubuntu
  ```
- **Audio input:** PulseAudio / PipeWire (`inputFormat: "pulse"`, `device: "default"`) or ALSA (`inputFormat: "alsa"`, e.g., `device: "hw:1,0"`).
- **Python 3.10+** (for the local `faster-whisper` server).

---

## 2. `s0lite/voice` API Contract

Any compatible local server must expose the following endpoint:

- **Request:** `POST /transcribe?language=<lang>&beam=<1|3>`
  - `Content-Type: application/octet-stream`
  - **Body:** Raw PCM (`16000 Hz`, 1 channel / mono, `s16le` — 2 bytes per sample)
  - `beam=1`: Live preview while recording (every `pollMs`, default `650 ms`)
  - `beam=3`: Final pass after `F5` / `Enter`
- **Response:** `200 OK`, JSON:
  ```json
  { "text": "Transcribed text" }
  ```

---

## 3. Setting Up a Minimal `faster-whisper` Server

Create a virtual environment and server script under `~/.local/share/s0lite-voice/`:

```bash
mkdir -p ~/.local/share/s0lite-voice
python3 -m venv ~/.local/share/s0lite-voice/venv
~/.local/share/s0lite-voice/venv/bin/pip install --upgrade pip faster-whisper numpy
```

Save `~/.local/share/s0lite-voice/server.py`:

```python
#!/usr/bin/env python3
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse
import numpy as np
from faster_whisper import WhisperModel

MODEL_NAME = os.environ.get("VOICE_MODEL", "small")
DEVICE = os.environ.get("VOICE_DEVICE", "cpu")
COMPUTE = os.environ.get("VOICE_COMPUTE", "int8")
HOST = os.environ.get("VOICE_HOST", "127.0.0.1")
PORT = int(os.environ.get("VOICE_PORT", "8178"))

model = WhisperModel(MODEL_NAME, device=DEVICE, compute_type=COMPUTE)


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        parsed = urlparse(self.path)
        if parsed.path != "/transcribe":
            self.send_error(404)
            return

        qs = parse_qs(parsed.query)
        lang = (qs.get("language") or ["de"])[0]
        beam = int((qs.get("beam") or ["1"])[0])
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length)
        if len(raw) < 2:
            self._json({"text": ""})
            return

        audio = np.frombuffer(raw, dtype=np.int16).astype(np.float32) / 32768.0
        segments, _ = model.transcribe(
            audio,
            language=lang or None,
            beam_size=max(1, min(beam, 5)),
            vad_filter=True,
        )
        text = " ".join(seg.text.strip() for seg in segments if seg.text.strip())
        self._json({"text": text})

    def _json(self, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        pass


if __name__ == "__main__":
    ThreadingHTTPServer((HOST, PORT), Handler).serve_forever()
```

---

## 4. Running as a `systemd --user` Background Service

Create `~/.config/systemd/user/s0lite-voice.service`:

```ini
[Unit]
Description=s0lite local voice transcription server
After=default.target

[Service]
Type=simple
Environment=VOICE_MODEL=small
Environment=VOICE_DEVICE=cpu
Environment=VOICE_COMPUTE=int8
ExecStart=%h/.local/share/s0lite-voice/venv/bin/python %h/.local/share/s0lite-voice/server.py
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
```

Enable and start the service:

```bash
systemctl --user daemon-reload
systemctl --user enable --now s0lite-voice
systemctl --user status s0lite-voice
```

Check logs:

```bash
journalctl --user -u s0lite-voice -f
```

*(Optional for GPU: set `VOICE_DEVICE=cuda` and `VOICE_COMPUTE=float16`.)*

---

## 5. Verification & `s0lite` Configuration

1. **Test the endpoint** (send 1 second of silence):
   ```bash
   dd if=/dev/zero bs=32000 count=1 2>/dev/null | \
     curl -s -X POST "http://127.0.0.1:8178/transcribe?language=en&beam=3" \
     -H "Content-Type: application/octet-stream" --data-binary @-
   # Expected output: {"text": ""}
   ```
2. **Use in `s0lite`:** By default `voice.url` already points to `http://127.0.0.1:8178/transcribe`. Press `F5` at the prompt, speak, and finish with `F5` or `Enter`.
3. **Custom settings** (e.g., ALSA instead of PulseAudio or default language `en`) can be set in `~/.s0lite/config/.s0lite/config.json` or via `S0LITE_VOICE_*` (see [Configuration Reference](configuration.md#7-self-update--voice-dictation)).

---

## 6. System Tray Applet (Status, Start, Stop, Restart)

For desktop panels, a small GTK3 tray applet is included at `scripts/s0lite-voice-applet.py` (`XApp.StatusIcon` for Cinnamon/MATE/XFCE with fallback to `AyatanaAppIndicator3`; requires `python3-gi` and `gir1.2-xapp-1.0` or `gir1.2-ayatanaappindicator3-0.1`):

- Displays live status (`Active` including port check on `127.0.0.1:8178`, `Loading…`, `Stopped`, `Error`).
- Provides menu actions for **Start**, **Stop**, **Restart**, and **Show Status & Logs**.

```bash
# Launch directly:
python3 scripts/s0lite-voice-applet.py &
```

Optional desktop login autostart (`~/.config/autostart/s0lite-voice-applet.desktop`):

```ini
[Desktop Entry]
Type=Application
Name=s0lite Voice Applet
Exec=python3 /path/to/s0lite/scripts/s0lite-voice-applet.py
Terminal=false
X-GNOME-Autostart-enabled=true
```
