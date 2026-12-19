#!/usr/bin/env python3
"""System-Tray-Applet zur Steuerung des s0lite-voice systemd --user Dienstes."""

import argparse
import os
import shutil
import socket
import subprocess
import threading

import gi

gi.require_version("Gtk", "3.0")
from gi.repository import GLib, Gtk  # noqa: E402

try:
    gi.require_version("XApp", "1.0")
    from gi.repository import XApp  # noqa: E402
    HAS_XAPP = True
except ValueError:
    HAS_XAPP = False

if not HAS_XAPP:
    gi.require_version("AyatanaAppIndicator3", "0.1")
    from gi.repository import AyatanaAppIndicator3  # noqa: E402


class VoiceApplet:
    def __init__(self, service: str, host: str, port: int, interval_ms: int = 3000):
        self.service = service
        self.host = host
        self.port = port
        self.interval_ms = interval_ms
        self._busy = False

        self.menu = Gtk.Menu()

        self.status_item = Gtk.MenuItem(label="Status: prüfe…")
        self.status_item.set_sensitive(False)
        self.menu.append(self.status_item)
        self.menu.append(Gtk.SeparatorMenuItem())

        self.start_item = Gtk.MenuItem(label="Starten")
        self.start_item.connect("activate", lambda _: self._run_action("start"))
        self.menu.append(self.start_item)

        self.stop_item = Gtk.MenuItem(label="Stoppen")
        self.stop_item.connect("activate", lambda _: self._run_action("stop"))
        self.menu.append(self.stop_item)

        self.restart_item = Gtk.MenuItem(label="Neu starten")
        self.restart_item.connect("activate", lambda _: self._run_action("restart"))
        self.menu.append(self.restart_item)

        self.menu.append(Gtk.SeparatorMenuItem())

        self.logs_item = Gtk.MenuItem(label="Status & Logs anzeigen")
        self.logs_item.connect("activate", lambda _: self._show_logs())
        self.menu.append(self.logs_item)

        self.quit_item = Gtk.MenuItem(label="Applet beenden")
        self.quit_item.connect("activate", lambda _: Gtk.main_quit())
        self.menu.append(self.quit_item)

        self.menu.show_all()

        if HAS_XAPP:
            self.tray = XApp.StatusIcon()
            self.tray.set_name("s0lite-voice-applet")
            self.tray.set_icon_name("audio-input-microphone-muted")
            self.tray.set_tooltip_text("s0lite Voice")
            self.tray.set_secondary_menu(self.menu)
            self.tray.set_primary_menu(self.menu)
            self.tray.set_visible(True)
        else:
            self.indicator = AyatanaAppIndicator3.Indicator.new(
                "s0lite-voice-applet",
                "audio-input-microphone-muted",
                AyatanaAppIndicator3.IndicatorCategory.APPLICATION_STATUS,
            )
            self.indicator.set_status(AyatanaAppIndicator3.IndicatorStatus.ACTIVE)
            self.indicator.set_title("s0lite Voice")
            self.indicator.set_menu(self.menu)

        self._refresh_async()
        GLib.timeout_add(self.interval_ms, self._on_tick)

    def _on_tick(self) -> bool:
        self._refresh_async()
        return True

    def _port_open(self) -> bool:
        try:
            with socket.create_connection((self.host, self.port), timeout=0.6):
                return True
        except OSError:
            return False

    def _query_state(self):
        res = subprocess.run(
            ["systemctl", "--user", "is-active", self.service],
            capture_output=True,
            text=True,
            timeout=3,
        )
        state = (res.stdout or res.stderr or "unknown").strip()
        listening = self._port_open() if state == "active" else False
        return state, listening

    def _refresh_async(self):
        def worker():
            try:
                state, listening = self._query_state()
            except Exception as exc:
                state, listening = f"error ({exc})", False
            GLib.idle_add(self._apply_state, state, listening)

        threading.Thread(target=worker, daemon=True).start()

    def _apply_state(self, state: str, listening: bool):
        if state == "active" and listening:
            icon = "audio-input-microphone"
            short = "Voice: Aktiv"
            detail = f"Status: Aktiv ({self.host}:{self.port} bereit)"
        elif state == "active":
            icon = "audio-input-microphone"
            short = "Voice: Lädt…"
            detail = f"Status: Aktiv (Port {self.port} lädt noch)"
        elif state in ("activating", "reloading"):
            icon = "audio-input-microphone"
            short = "Voice: Startet…"
            detail = f"Status: {state}"
        elif state == "failed":
            icon = "dialog-error"
            short = "Voice: Fehler"
            detail = "Status: Fehler (failed)"
        else:
            icon = "audio-input-microphone-muted"
            short = "Voice: Aus"
            detail = f"Status: Gestoppt ({state})"

        if HAS_XAPP:
            self.tray.set_icon_name(icon)
            self.tray.set_tooltip_text(detail)
        else:
            self.indicator.set_icon_full(icon, short)
            self.indicator.set_label(short, "Voice: Startet…")

        self.status_item.set_label(detail)

        is_running = state in ("active", "activating", "reloading")
        self.start_item.set_sensitive(not self._busy and not is_running)
        self.stop_item.set_sensitive(not self._busy and is_running)
        self.restart_item.set_sensitive(not self._busy)
        return False

    def _notify(self, title: str, body: str):
        if shutil.which("notify-send"):
            subprocess.Popen(["notify-send", title, body])

    def _run_action(self, action: str):
        if self._busy:
            return
        self._busy = True
        self.start_item.set_sensitive(False)
        self.stop_item.set_sensitive(False)
        self.restart_item.set_sensitive(False)

        def worker():
            err_msg = ""
            try:
                res = subprocess.run(
                    ["systemctl", "--user", action, self.service],
                    capture_output=True,
                    text=True,
                    timeout=10,
                )
                if res.returncode != 0:
                    err_msg = (res.stderr or res.stdout or f"Exit {res.returncode}").strip()
            except Exception as exc:
                err_msg = str(exc)

            def finish():
                self._busy = False
                if err_msg:
                    self._notify("s0lite Voice Fehler", f"{action}: {err_msg}")
                self._refresh_async()
                return False

            GLib.idle_add(finish)

        threading.Thread(target=worker, daemon=True).start()

    def _show_logs(self):
        def worker():
            status_out = subprocess.run(
                ["systemctl", "--user", "status", "--no-pager", "-n", "15", self.service],
                capture_output=True,
                text=True,
                timeout=5,
            )
            logs_out = subprocess.run(
                ["journalctl", "--user", "-u", self.service, "-n", "30", "--no-pager"],
                capture_output=True,
                text=True,
                timeout=5,
            )
            text = (
                f"=== systemctl --user status {self.service} ===\n"
                f"{status_out.stdout or status_out.stderr}\n"
                f"=== Letzte Logs ===\n"
                f"{logs_out.stdout or logs_out.stderr}"
            )
            GLib.idle_add(self._open_log_dialog, text)

        threading.Thread(target=worker, daemon=True).start()

    def _open_log_dialog(self, text: str):
        dlg = Gtk.Dialog(title=f"s0lite Voice — {self.service}", flags=0)
        dlg.set_default_size(760, 480)
        dlg.add_button("Schließen", Gtk.ResponseType.CLOSE)

        sw = Gtk.ScrolledWindow()
        sw.set_hexpand(True)
        sw.set_vexpand(True)
        tv = Gtk.TextView()
        tv.set_editable(False)
        tv.set_monospace(True)
        tv.get_buffer().set_text(text)
        sw.add(tv)

        box = dlg.get_content_area()
        box.pack_start(sw, True, True, 0)
        dlg.show_all()
        dlg.run()
        dlg.destroy()
        return False


def main():
    parser = argparse.ArgumentParser(description="s0lite-voice System-Tray-Applet")
    parser.add_argument("--service", default=os.environ.get("S0LITE_VOICE_SERVICE", "s0lite-voice"))
    parser.add_argument("--host", default=os.environ.get("VOICE_HOST", "127.0.0.1"))
    parser.add_argument("--port", type=int, default=int(os.environ.get("VOICE_PORT", "8178")))
    parser.add_argument("--interval-ms", type=int, default=3000)
    args = parser.parse_args()

    VoiceApplet(args.service, args.host, args.port, args.interval_ms)
    Gtk.main()


if __name__ == "__main__":
    main()
