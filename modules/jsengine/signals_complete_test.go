package jsengine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestAllSignalsIsComplete parses the Signal consts in necessity.go and fails
// if AllSignals misses any. Consumers rely on AllSignals to check their own
// tables; an unmapped signal would silently get scripts dropped. SignalNone,
// the zero value, is skipped.
func TestAllSignalsIsComplete(t *testing.T) {
	declared := signalConstNames(t)
	if len(declared) == 0 {
		t.Fatal("found no Signal constants in necessity.go -- has the const block moved?")
	}

	listed := make(map[Signal]bool, len(AllSignals))
	for _, signal := range AllSignals {
		listed[signal] = true
	}

	for name, value := range declared {
		if !listed[value] {
			t.Errorf("const %s (%q) is not in AllSignals -- add it there and to "+
				"modules.necessityGoals, or scripts emitting only it will be dropped",
				name, value)
		}
	}

	if len(AllSignals) != len(declared) {
		t.Errorf("AllSignals has %d entries but necessity.go declares %d non-empty "+
			"Signal constants", len(AllSignals), len(declared))
	}

	if len(listed) != len(AllSignals) {
		t.Errorf("AllSignals contains duplicates: %d entries, %d distinct",
			len(AllSignals), len(listed))
	}
}

// signalConstNames returns {const name: value} for every `X Signal = "..."`
// declaration in necessity.go, skipping the empty-valued SignalNone.
func signalConstNames(t *testing.T) map[string]Signal {
	t.Helper()

	file, err := parser.ParseFile(token.NewFileSet(), "necessity.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing necessity.go: %v", err)
	}

	out := map[string]Signal{}
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.CONST {
			continue
		}
		for _, spec := range genDecl.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			// Only `name Signal = <literal>`; an untyped or grouped const
			// carries no type here and is not a signal.
			typeIdent, ok := valueSpec.Type.(*ast.Ident)
			if !ok || typeIdent.Name != "Signal" {
				continue
			}
			for i, name := range valueSpec.Names {
				if i >= len(valueSpec.Values) {
					continue
				}
				lit, ok := valueSpec.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				// The literal is always a plain double-quoted string.
				value := lit.Value[1 : len(lit.Value)-1]
				if value == "" {
					continue
				}
				out[name.Name] = Signal(value)
			}
		}
	}
	return out
}
