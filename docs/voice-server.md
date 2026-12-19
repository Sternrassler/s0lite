# Voice-Server im Hintergrund einrichten

`s0lite/voice` nimmt Sprache lokal per `ffmpeg` auf und sendet die Audiodaten per HTTP an einen lokalen Transkriptions-Server (Standard: `http://127.0.0.1:8178/transcribe`). Diese Anleitung zeigt die Voraussetzungen, den API-Vertrag und die Einrichtung als `systemd --user`-Hintergrunddienst unter Linux.

---

## 1. Systemvoraussetzungen

- **`ffmpeg`** (Standardpfad `/usr/bin/ffmpeg`):
  ```bash
  sudo apt install -y ffmpeg   # Debian/Ubuntu
  ```
- **Audio-Eingabe:** PulseAudio / PipeWire (`inputFormat: "pulse"`, `device: "default"`) oder ALSA (`inputFormat: "alsa"`, z. B. `device: "hw:1,0"`).
- **Python 3.10+** (für den lokalen `faster-whisper`-Server).

---

## 2. API-Vertrag von `s0lite/voice`

Jeder kompatible lokale Server muss folgenden Endpunkt bereitstellen:

- **Request:** `POST /transcribe?language=<lang>&beam=<1|3>`
  - `Content-Type: application/octet-stream`
  - **Body:** Rohes PCM (`16000 Hz`, 1 Kanal / Mono, `s16le` — 2 Bytes pro Sample)
  - `beam=1`: Live-Vorschau während der Aufnahme (alle `pollMs`, Standard `650 ms`)
  - `beam=3`: Finaler Durchlauf nach `F5` / `Enter`
- **Response:** `200 OK`, JSON:
  ```json
  { "text": "Transkribierter Text" }
  ```

---

## 3. Minimalen `faster-whisper`-Server anlegen

Lege ein virtuelles Environment und ein kleines Server-Skript unter `~/.local/share/s0lite-voice/` an:

```bash
mkdir -p ~/.local/share/s0lite-voice
python3 -m venv ~/.local/share/s0lite-voice/venv
~/.local/share/s0lite-voice/venv/bin/pip install --upgrade pip faster-whisper numpy
```

Speichere `~/.local/share/s0lite-voice/server.py`:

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

## 4. Als `systemd --user`-Dienst im Hintergrund starten

Erstelle `~/.config/systemd/user/s0lite-voice.service`:

```ini
[Unit]
Description=s0lite lokaler Voice-Transkriptions-Server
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

Dienst aktivieren und starten:

```bash
systemctl --user daemon-reload
systemctl --user enable --now s0lite-voice
systemctl --user status s0lite-voice
```

Logs prüfen:

```bash
journalctl --user -u s0lite-voice -f
```

*(Optional für GPU: `VOICE_DEVICE=cuda` und `VOICE_COMPUTE=float16` setzen.)*

---

## 5. Funktionstest & `s0lite`-Konfiguration

1. **Endpunkt testen** (1 Sekunde Stille senden):
   ```bash
   dd if=/dev/zero bs=32000 count=1 2>/dev/null | \
     curl -s -X POST "http://127.0.0.1:8178/transcribe?language=de&beam=3" \
     -H "Content-Type: application/octet-stream" --data-binary @-
   # Erwartete Ausgabe: {"text": ""}
   ```
2. **In `s0lite` nutzen:** Standardmäßig ist `voice.url` bereits auf `http://127.0.0.1:8178/transcribe` eingestellt. Im Prompt `F5` drücken, sprechen, mit `F5` oder `Enter` abschließen.
3. **Abweichende Einstellungen** (z. B. ALSA statt PulseAudio) in `~/.s0lite/config/.s0lite/config.json` oder über `S0LITE_VOICE_*` setzen (siehe [Konfigurationsreferenz](configuration.md#7-self-update--voice-diktat)).

---

## 6. System-Tray-Applet (Status, Start, Stop, Restart)

Für die Desktop-Leiste liegt unter `scripts/s0lite-voice-applet.py` ein kleines GTK3-Tray-Applet (`XApp.StatusIcon` für Cinnamon/MATE/XFCE mit Fallback auf `AyatanaAppIndicator3`) bei (benötigt `python3-gi` sowie `gir1.2-xapp-1.0` oder `gir1.2-ayatanaappindicator3-0.1`):

- Zeigt den Live-Status (`Aktiv` inkl. Port-Check auf `127.0.0.1:8178`, `Lädt…`, `Aus`, `Fehler`).
- Bietet im Menü **Starten**, **Stoppen**, **Neu starten** sowie **Status & Logs anzeigen**.

```bash
# Direkt starten:
python3 scripts/s0lite-voice-applet.py &
```

Optional für den automatischen Start beim Desktop-Login (`~/.config/autostart/s0lite-voice-applet.desktop`):

```ini
[Desktop Entry]
Type=Application
Name=s0lite Voice Applet
Exec=python3 /pfad/zu/s0lite/scripts/s0lite-voice-applet.py
Terminal=false
X-GNOME-Autostart-enabled=true
```
