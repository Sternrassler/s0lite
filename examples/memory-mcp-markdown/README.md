# memory-mcp-markdown (Referenz-MCP-Adapter)

Eigenständiger, dependency-freier Referenz-MCP-Adapter (Go stdlib, Stdio JSON-RPC 2.0) für das `memory`-Plugin von `s0lite`.

## Zielbild: Zentrales Brain + Alt-Quellen (Brain & Repo-Wikis)

- **Zentrales Brain (`--root /home/ix/vscode/memory`):** Einziger Schreibort für `remember`, `update` und `forget` (Markdown-Dateien unter `<root>/global/` und `<root>/projects/<project_id>/`).
- **Zusätzliche Read-Only-Quellen (`--source`, mehrfach angebbar; Verzeichnisse oder einzelne `.md`-Dateien):**
  - `/home/ix/vscode/brain`
  - `/home/ix/vscode/eveonline/docs/wiki`
  - `/home/ix/vscode/Spiele/epic-auto-towers/wiki`
  - `/home/ix/vscode/Spiele/factorio-wiki`
  - `/home/ix/vscode/Spiele/tower-dominion/wiki`
- Alt-Quellen werden bei `recall`, `list` und `get` read-only mitdurchsucht und nie verändert.
- `consolidate` läuft strikt read-only (`dry_run: true`) und meldet Duplikate sowie Migrationskandidaten aus Alt-Quellen.

## Beispielkonfiguration in `mcp.json`

`s0lite` erwartet Server im `servers`-Array mit explizitem `name` und `transport` (kein `mcpServers`-Objekt):

```json
{
  "servers": [
    {
      "name": "memory",
      "transport": "stdio",
      "command": "/home/ix/.s0lite/bin/memory-mcp-markdown",
      "args": [
        "--root", "/home/ix/vscode/memory",
        "--source", "/home/ix/vscode/brain",
        "--source", "/home/ix/vscode/eveonline/docs/wiki",
        "--source", "/home/ix/vscode/Spiele/epic-auto-towers/wiki",
        "--source", "/home/ix/vscode/Spiele/factorio-wiki",
        "--source", "/home/ix/vscode/Spiele/tower-dominion/wiki"
      ]
    }
  ]
}
```

Aktivierung in `~/.s0lite/config/.s0lite/config.json`:

```json
{
  "memory": {
    "enabled": true,
    "server": "memory",
    "write_policy": "confirm",
    "timeout_seconds": 10,
    "preload": {
      "enabled": true,
      "query": "",
      "limit": 10,
      "token_budget": 1000
    }
  }
}
```

Prüfung nach dem Start: `/memory` zeigt Status (`enabled`, `server`, `write_policy`, `isolate`), aktive `memory_*`-Tools und `health`-Ausgabe (bzw. `error:` bei Startfehlern).

## Frontmatter, Filter & Suche

- `remember` schreibt optionales Frontmatter (`kind`, `source`, `tags`) an den Dateianfang, sobald eines der Felder gesetzt ist; beim Einlesen trennt `scanRoot` das Frontmatter sauber vom Body (`content`). Bestehende Markdown-Dateien ohne Frontmatter bleiben unverändert lesbar.
- `list` und `recall` unterstützen optionales Filtern nach `kind` (z. B. `procedural`).
- `recall` nutzt OR-Token-Scoring (sortiert nach Trefferanzahl, dann `created_at` DESC, dann `id` ASC) statt strikter UND-Verknüpfung.
