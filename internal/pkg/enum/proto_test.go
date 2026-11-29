package enum

import (
	"math"
	"os"
	"strings"
	"testing"
)

var (
	protoEvent = Entry{Table: "public.event_type", ID: "id", Label: "sid"}
	protoCfg   = ProtoConfig{Output: "p", Package: "x.v1", GoPackage: "example.com/x/v1;xv1"}
)

func TestEntry_ProtoFile(t *testing.T) {
	tests := []struct{ table, want string }{
		{"public.evenement_type", "ref_evenement_type.proto"},
		{"vente_etape", "ref_vente_etape.proto"},
	}
	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			if got := (Entry{Table: tt.table}).ProtoFile(); got != tt.want {
				t.Errorf("ProtoFile() = %q, want %q", got, tt.want)
			}
		})
	}
}

func renderProto(t *testing.T, e Entry, p ProtoConfig, rows ...Row) string {
	t.Helper()
	got, err := RenderProto(e, p, rows)
	if err != nil {
		t.Fatalf("RenderProto() error = %v", err)
	}

	return string(got)
}

func TestRenderProto(t *testing.T) {
	withComment := protoEvent
	withComment.Comment = "label"
	zero := protoEvent
	zero.AllowZero = true

	t.Run("output", func(t *testing.T) {
		want, err := os.ReadFile("testdata/eventtype.proto.golden")
		if err != nil {
			t.Fatalf("golden = %v", err)
		}
		got := renderProto(t, withComment, protoCfg, commented(1, "r1", "RDV d'estimation"), row(5, "ddv_proposition"))
		if got != string(want) {
			t.Errorf("RenderProto() =\n%s\nwant\n%s", got, want)
		}
	})

	t.Run("without go_package", func(t *testing.T) {
		got := renderProto(t, protoEvent, ProtoConfig{Output: "p", Package: "x.v1"}, row(1, "r1"))
		if strings.Contains(got, "go_package") {
			t.Errorf("RenderProto() has a go_package option:\n%s", got)
		}
		if !strings.Contains(got, "package x.v1;\n\n// EventType is") {
			t.Errorf("RenderProto() leaves a gap where the option was:\n%s", got)
		}
	})

	t.Run("label column is the comment when no comment column", func(t *testing.T) {
		got := renderProto(t, protoEvent, protoCfg, row(1, "Dossier créé"))
		if want := "  // Dossier créé\n  EVENT_TYPE_DOSSIER_CREE = 1;\n"; !strings.Contains(got, want) {
			t.Errorf("RenderProto() =\n%s\nwant it to contain\n%s", got, want)
		}
	})

	t.Run("comment is one line", func(t *testing.T) {
		got := renderProto(t, withComment, protoCfg, commented(1, "r1", "a\n b\t c"))
		if want := "  // a b c\n  EVENT_TYPE_R1 = 1;\n"; !strings.Contains(got, want) {
			t.Errorf("RenderProto() =\n%s\nwant it to contain\n%s", got, want)
		}
	})

	t.Run("blank comment adds nothing", func(t *testing.T) {
		got := renderProto(t, withComment, protoCfg, commented(1, "r1", "  \n"))
		if want := "  EVENT_TYPE_UNSPECIFIED = 0;\n  EVENT_TYPE_R1 = 1;\n"; !strings.Contains(got, want) {
			t.Errorf("RenderProto() =\n%s\nwant it to contain\n%s", got, want)
		}
	})

	t.Run("row 0 is the zero value", func(t *testing.T) {
		got := renderProto(t, zero, protoCfg, row(0, "dossier saisie"), row(1100, "dossier créé"))
		want := "enum EventType {\n  // dossier saisie\n  EVENT_TYPE_DOSSIER_SAISIE = 0;\n"
		if !strings.Contains(got, want) {
			t.Errorf("RenderProto() =\n%s\nwant it to contain\n%s", got, want)
		}
		// A lint directive here would become the doc comment of the generated constant.
		if strings.Contains(got, "buf:lint") {
			t.Errorf("RenderProto() writes a lint directive:\n%s", got)
		}
		if strings.Contains(got, "UNSPECIFIED") {
			t.Errorf("RenderProto() adds UNSPECIFIED next to a row 0:\n%s", got)
		}
	})

	t.Run("allow_zero without a row 0 still gets UNSPECIFIED", func(t *testing.T) {
		got := renderProto(t, zero, protoCfg, row(1, "a"))
		if want := "  EVENT_TYPE_UNSPECIFIED = 0;\n"; !strings.Contains(got, want) {
			t.Errorf("RenderProto() =\n%s\nwant it to contain\n%s", got, want)
		}
	})

	t.Run("a row 0 named unspecified is not a clash", func(t *testing.T) {
		got := renderProto(t, zero, protoCfg, row(0, "unspecified"))
		if strings.Count(got, "EVENT_TYPE_UNSPECIFIED = 0;") != 1 {
			t.Errorf("RenderProto() =\n%s\nwant one EVENT_TYPE_UNSPECIFIED", got)
		}
	})
}

func TestRenderProto_Errors(t *testing.T) {
	tests := []struct {
		name     string
		rows     []Row
		contains []string
	}{
		{"a row named unspecified", []Row{row(1, "Unspecified")}, []string{"public.event_type", "id 1", "UNSPECIFIED"}},
		{"an id above int32", []Row{row(math.MaxInt32+1, "big")}, []string{"public.event_type", "2147483648", "int32"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RenderProto(protoEvent, protoCfg, tt.rows)
			if err == nil {
				t.Fatal("RenderProto() error = nil, want an error")
			}
			for _, s := range tt.contains {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not contain %q", err, s)
				}
			}
		})
	}
}
