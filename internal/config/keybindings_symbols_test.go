package config

import "testing"

func TestSymbolSearchKeybindings(t *testing.T) {
	byKey := map[string]string{}
	for _, b := range DefaultKeybindings() {
		if prev, ok := byKey[b.Key]; ok {
			t.Errorf("duplicate default binding for key %q: %q and %q", b.Key, prev, b.Command)
		}
		byKey[b.Key] = b.Command
	}
	// Outline and workspace-symbol search ship without default chords: the
	// commands stay palette-invocable and users bind their own keys (a
	// prescribed chord can collide with plugin chords, e.g. Ctrl+K W).
	if got, ok := byKey["ctrl+k g"]; ok {
		t.Errorf("ctrl+k g = %q, want no default binding for sidebar.outline", got)
	}
	if got, ok := byKey["ctrl+k w"]; ok {
		t.Errorf("ctrl+k w = %q, want no default binding for editor.goToWorkspaceSymbol", got)
	}
	if got := byKey["ctrl+t"]; got != "terminal.toggle" {
		t.Errorf("ctrl+t = %q, want terminal.toggle unchanged", got)
	}
	for _, b := range DefaultKeybindings() {
		if b.Key == "ctrl+shift+o" {
			t.Errorf("ctrl+shift+o must not be the outline binding (unreliable in terminals), got %q", b.Command)
		}
	}
	if !ForceKeyCommands["terminal.toggle"] {
		t.Error("terminal.toggle must remain a force key")
	}
}
