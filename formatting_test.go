package main

import (
	"testing"

	"ahoy"
)

func TestFormattingEditsFormatsWholeDocument(t *testing.T) {
	content := "@ f || do\n\tloop i:0 to 2 do\n\t\tprint(i)\n\t$\n$\n"
	edits := formattingEdits(content)
	if len(edits) != 1 {
		t.Fatalf("got %d edits, want 1", len(edits))
	}
	want := ahoy.FormatSource(content)
	if edits[0].NewText != want {
		t.Errorf("edit text does not match the shared formatter:\n--- want ---\n%s\n--- got ---\n%s", want, edits[0].NewText)
	}
	if edits[0].Range.Start.Line != 0 || edits[0].Range.Start.Character != 0 {
		t.Errorf("edit should start at the beginning of the document: %+v", edits[0].Range.Start)
	}
	// The input ends with a newline, so the final empty line is the range end.
	if edits[0].Range.End.Line != 5 || edits[0].Range.End.Character != 0 {
		t.Errorf("edit should cover the whole document: %+v", edits[0].Range.End)
	}
	if want != "@ f || do\n  loop i:0 to 2 do print(i) $\n$\n" {
		t.Errorf("unexpected formatted output:\n%s", want)
	}
}

func TestFormattingEditsNoChange(t *testing.T) {
	content := "@ f || do\n  loop i:0 to 2 do print(i) $\n$\n"
	edits := formattingEdits(content)
	if len(edits) != 0 {
		t.Errorf("already formatted document should produce no edits, got %d", len(edits))
	}
}

func TestFormattingEditsUserSwitchExample(t *testing.T) {
	content := "@ joint_type_name |t:int| string do\n\tswitch t:\n\t\ton BoneJoint.bone_hinge:\n\t\t\treturn \"hinge\";\n\t\t_: return \"fixed\";\n\t$\n$\n"
	edits := formattingEdits(content)
	if len(edits) != 1 {
		t.Fatalf("got %d edits, want 1", len(edits))
	}
	if edits[0].NewText != "@ joint_type_name |t:int| string do\n  switch t:\n    on BoneJoint.bone_hinge: return \"hinge\";\n    _: return \"fixed\";\n  $\n$\n" {
		t.Errorf("unexpected switch formatting:\n%s", edits[0].NewText)
	}
}

func TestFormattingEditsGroupedLocals(t *testing.T) {
	content := "@ f || do\n\tx: float = 0.0\n\ty: float = 0.0\n\tz: float = 0.0\n$\n"
	edits := formattingEdits(content)
	if len(edits) != 1 {
		t.Fatalf("got %d edits, want 1", len(edits))
	}
	want := "@ f || do (x, y, z): float = 0.0 $\n"
	if edits[0].NewText != want {
		t.Errorf("unexpected grouped-local formatting:\n--- want ---\n%s\n--- got ---\n%s", want, edits[0].NewText)
	}
}
