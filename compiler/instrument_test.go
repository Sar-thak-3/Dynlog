package compiler

import (
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

func TestInstrumentFileDiscoversVariablesAtBoundaries(t *testing.T) {
	source := `package sample
func Process(input int) int {
    first := input + 1
    second := first * 2
    if second > 0 {
        inner := second + 3
        _ = inner
    }
    return second
}
`
	result, err := InstrumentFile("sample.go", []byte(source), Options{RuntimeImport: "example.com/dynlog/runtime"})
	if err != nil {
		t.Fatalf("InstrumentFile() error = %v", err)
	}
	if !result.Changed {
		t.Fatal("expected source to be instrumented")
	}
	if len(result.Probes) < 5 {
		t.Fatalf("expected multiple probes, got %d", len(result.Probes))
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "generated.go", result.Source, parser.AllErrors); err != nil {
		t.Fatalf("generated source does not parse: %v\n%s", err, result.Source)
	}

	contains := func(names []string, wanted string) bool {
		for _, name := range names {
			if name == wanted {
				return true
			}
		}
		return false
	}
	foundFirstAndSecond := false
	foundInner := false
	for _, probe := range result.Probes {
		names := make([]string, 0, len(probe.Variables))
		for _, variable := range probe.Variables {
			names = append(names, variable.Name)
		}
		if contains(names, "first") && contains(names, "second") {
			foundFirstAndSecond = true
		}
		if contains(names, "inner") {
			foundInner = true
		}
	}
	if !foundFirstAndSecond {
		t.Fatal("no probe discovered both first and second variables")
	}
	if !foundInner {
		t.Fatal("no probe discovered inner scoped variable")
	}
	if !strings.Contains(string(result.Source), "_dynlogS := _dynlogGate_") || !strings.Contains(string(result.Source), "_dynlogS.Begin(") {
		t.Fatal("generated source does not load the probe table once and index it")
	}
	if !strings.Contains(string(result.Source), ".Emit()") {
		t.Fatal("generated source does not finish the runtime capture")
	}
	if !strings.Contains(string(result.Source), ".Add(") {
		t.Fatal("generated source does not support variable selection")
	}
}

func TestInstrumentFileLeavesInputUntouched(t *testing.T) {
	source := []byte("package sample\nfunc f(x int) { y := x + 1; _ = y }\n")
	before := string(source)
	_, err := InstrumentFile("sample.go", source, Options{RuntimeImport: "example.com/dynlog/runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if string(source) != before {
		t.Fatal("InstrumentFile modified its input buffer")
	}
}

func TestInstrumentFileDoesNotChangeFunctionWithoutVariables(t *testing.T) {
	source := []byte("package sample\nfunc f() { println(\"hello\") }\n")
	result, err := InstrumentFile("sample.go", source, Options{RuntimeImport: "example.com/dynlog/runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Changed {
		t.Fatal("expected function without in-scope variables to remain unchanged")
	}
}

func TestInstrumentedFunctionKeepsColdOriginalBody(t *testing.T) {
	source := `package sample
func Process(input int) int {
    first := input + 1
    return first
}
`
	result, err := InstrumentFile("sample.go", []byte(source), Options{RuntimeImport: "example.com/dynlog/runtime"})
	if err != nil {
		t.Fatalf("InstrumentFile() error = %v", err)
	}
	generated := string(result.Source)
	if !strings.Contains(generated, "_dynlogTraced_") {
		t.Fatal("expected traced helper function")
	}
	if !strings.Contains(generated, ".Enabled()") {
		t.Fatal("expected function-level cold-path gate")
	}
	if !strings.Contains(generated, "return first") {
		t.Fatal("expected original body to remain in generated function")
	}
}

func TestInstrumentFileChoosesNonCollidingRuntimeAlias(t *testing.T) {
	source := `package sample
var dynlogrt int
func f(input int) {
    dynlogrt := input + 1
    _ = dynlogrt
}
`
	result, err := InstrumentFile("sample.go", []byte(source), Options{RuntimeImport: "example.com/dynlog/runtime"})
	if err != nil {
		t.Fatalf("InstrumentFile() error = %v", err)
	}
	if !strings.Contains(string(result.Source), `dynlogrt1 "example.com/dynlog/runtime"`) {
		t.Fatalf("expected a collision-free import alias, generated source:\n%s", result.Source)
	}
}
