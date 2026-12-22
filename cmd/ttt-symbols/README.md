# ttt-symbols

Standalone C# symbol server (LSP over stdin/stdout) for TTT, as a secondary
server next to Roslyn; it does not replace semantic features.

## Install

```sh
go install ./cmd/ttt-symbols
```

Requires `rg` (ripgrep) on `PATH`.

Merge the `lsp.servers` entries from [`settings.csharp-symbols.json`](../../config/settings.csharp-symbols.json)
into TTT settings: Roslyn `"order": 0`, `fastnav` `"order": 1`. Put `ttt-symbols`
on `PATH`, or use its absolute path in `command`.

## Capabilities

- `workspace/symbol`: open-buffer overlay — unsaved `didOpen`/`didChange`
  text replaces disk until `didClose`; closed files via ripgrep declarations.
- `textDocument/references`: exact identifier search over open text and disk.
- `textDocument/implementation`: base-type walk plus on-demand grep; async
  disk index cached under the user cache dir (`ttt-symbols/index`),
  refreshed in the background, at most once a minute.

Files are capped at 2 MiB; `bin`, `obj`, and `node_modules` are excluded.
Search is approximate — no semantic resolution.

## Verify

```sh
go test ./internal/symbolserver/ ./internal/symbolindex/
```
