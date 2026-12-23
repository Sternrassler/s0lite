# memory-mcp-markdown (Referenz-MCP-Adapter)

Eigenständiger, dependency-freier Referenz-MCP-Adapter (Go stdlib, Stdio JSON-RPC 2.0) für das `memory`-Plugin von `s0lite`.

## Zielbild: Zentrales Brain + Alt-Quellen (Brain & Repo-Wikis)

- **Zentrales Brain (`--root /home/ix/vscode/memory`):** Einziger Schreibort für `remember`, `update` und `forget` (Markdown-Dateien unter `<root>/global/` und `<root>/projects/<project_id>/`).
- **Zusätzliche Read-Only-Quellen (`--source`, mehrfach angebbar):**
  - `/home/ix/vscode/brain`
  - `/home/ix/vscode/eveonline/docs/wiki`
  - `/home/ix/vscode/Spiele/epic-auto-towers/wiki`
  - `/home/ix/vscode/Spiele/factorio-wiki`
  - `/home/ix/vscode/Spiele/tower-dominion/wiki`
- Alt-Quellen werden bei `recall`, `list` und `get` read-only mitdurchsucht und nie verändert.
- `consolidate` läuft strikt read-only (`dry_run: true`) und meldet Duplikate sowie Migrationskandidaten aus Alt-Quellen.

## Beispielkonfiguration in `mcp.json`

```json
{
  "mcpServers": {
    "memory": {
      "command": "go",
      "args": [
        "run", "./examples/memory-mcp-markdown",
        "--root", "/home/ix/vscode/memory",
        "--source", "/home/ix/vscode/brain",
        "--source", "/home/ix/vscode/eveonline/docs/wiki",
        "--source", "/home/ix/vscode/Spiele/epic-auto-towers/wiki",
        "--source", "/home/ix/vscode/Spiele/factorio-wiki",
        "--source", "/home/ix/vscode/Spiele/tower-dominion/wiki"
      ]
    }
  }
}
```
