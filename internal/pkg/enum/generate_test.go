package enum

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// write is the part of Generate that needs no database.
func TestWrite(t *testing.T) {
	entry := Entry{Table: "ref.event_type", ID: "id", Label: "sid"}
	big := Entry{Table: "ref.big_type", ID: "id", Label: "sid"}
	rows := []Row{row(1, "r1"), row(6, "conge")}
	bigRows := []Row{row(math.MaxInt32+1, "big")}

	withProto := func(t *testing.T, entries ...Entry) Config {
		t.Helper()
		// The proto directory does not exist yet: write creates it.
		return Config{
			Output: filepath.Join(t.TempDir(), "ref"),
			Proto:  &ProtoConfig{Output: filepath.Join(t.TempDir(), "contracts", "x", "v1"), Package: "x.v1"},
			Enums:  entries,
		}
	}
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	t.Run("proto: writes one file per table next to the Go one", func(t *testing.T) {
		c := withProto(t, entry)
		if err := write(c, [][]Row{rows}, nil); err != nil {
			t.Fatalf("write() error = %v", err)
		}
		proto, err := os.ReadFile(filepath.Join(c.Proto.Output, "ref_event_type.proto"))
		if err != nil {
			t.Fatalf("proto file not generated = %v", err)
		}
		if !strings.Contains(string(proto), "enum EventType {") {
			t.Errorf("proto file does not declare the enum:\n%s", proto)
		}
		if !exists(filepath.Join(c.Output, "eventtype", "eventtype.go")) {
			t.Error("Go file not generated")
		}
	})

	t.Run("proto: absent, no proto file", func(t *testing.T) {
		c := withProto(t, entry)
		protoDir := c.Proto.Output
		c.Proto = nil
		var out strings.Builder
		if err := write(c, [][]Row{rows}, &out); err != nil {
			t.Fatalf("write() error = %v", err)
		}
		if exists(protoDir) || strings.Contains(out.String(), ".proto") {
			t.Errorf("a proto file was written without [proto]; summary:\n%s", out.String())
		}
	})

	t.Run("proto: summary names both files", func(t *testing.T) {
		c := withProto(t, entry)
		var out strings.Builder
		if err := write(c, [][]Row{rows}, &out); err != nil {
			t.Fatalf("write() error = %v", err)
		}
		for _, file := range []string{
			filepath.Join(c.Output, "eventtype", "eventtype.go"),
			filepath.Join(c.Proto.Output, "ref_event_type.proto"),
		} {
			if want := "generated " + file + " from ref.event_type\n"; !strings.Contains(out.String(), want) {
				t.Errorf("summary %q does not contain %q", out.String(), want)
			}
		}
	})

	t.Run("proto error on the second table writes nothing", func(t *testing.T) {
		c := withProto(t, entry, big)
		err := write(c, [][]Row{rows, bigRows}, nil)
		if err == nil || !strings.Contains(err.Error(), "int32") {
			t.Fatalf("write() error = %v, want an int32 error", err)
		}
		if exists(c.Output) || exists(c.Proto.Output) {
			t.Error("files were written although a table failed")
		}
	})

	// Proto enum values share the scope of the package: buf rejects the pair.
	vente := Entry{Table: "ref.vente", ID: "id", Label: "sid"}
	venteEtape := Entry{Table: "ref.vente_etape", ID: "id", Label: "sid"}
	clash := [][]Row{{row(1, "etape foo")}, {row(1, "foo")}}

	t.Run("two tables giving the same proto value write nothing", func(t *testing.T) {
		c := withProto(t, vente, venteEtape)
		err := write(c, clash, nil)
		if err == nil {
			t.Fatal("write() error = nil, want an error")
		}
		for _, s := range []string{"ref.vente", "ref.vente_etape", "VENTE_ETAPE_FOO"} {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("error %q does not contain %q", err, s)
			}
		}
		if exists(c.Output) || exists(c.Proto.Output) {
			t.Error("files were written although two tables clash")
		}
	})

	t.Run("the clashing tables without proto are valid", func(t *testing.T) {
		c := withProto(t, vente, venteEtape)
		c.Proto = nil
		if err := write(c, clash, nil); err != nil {
			t.Fatalf("write() error = %v", err)
		}
	})

	t.Run("the same tables without proto are valid", func(t *testing.T) {
		c := withProto(t, entry, big)
		c.Proto = nil
		if err := write(c, [][]Row{rows, bigRows}, nil); err != nil {
			t.Fatalf("write() error = %v", err)
		}
	})
}
