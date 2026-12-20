# Search C# workspace declarations

Use `ttt-symbols` as a secondary C# language server for workspace symbol search.
Keep Roslyn for semantic features such as diagnostics, completion, and navigation.
The standalone server uses standard Language Server Protocol (LSP) over stdin
and stdout and does not require TTT. Before you start, install ripgrep and make
`rg` available on the server's `PATH`.

1. From the repository root, install the server:

   ```sh
   go install ./cmd/ttt-symbols
   ```

2. In your TTT settings, merge the two `lsp.servers` entries from
   [`settings.csharp-symbols.json`](../../config/settings.csharp-symbols.json).
   If you already have a Roslyn entry, keep its settings; add `ttt-symbols` with
   `"order": 1`. Make both server executables available on TTT's `PATH`, or use
   their absolute paths in `command`.

To verify the server independently of the editor, run the protocol test:

```sh
go test ./cmd/ttt-symbols -run TestWorkspaceSymbolDocumentLifecycle
```

For closed files, the server uses ripgrep to find C# type declarations under
the supplied workspace roots without building a workspace index. The preview
honors ripgrep's ignore rules and skips `bin`, `obj`, `node_modules`, and
files larger than 2 MiB.
Until a document closes, the full text sent by the client replaces the disk
version in search results. Search is approximate: it doesn't resolve references
or evaluate conditional compilation.
