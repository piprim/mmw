package scaffold_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piprim/mmw/pkg/scaffold"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	rootGo   = "facturation.go"
	topicsGo = "internal/adapters/outbound/events/topics.go"
	protoGo  = "internal/adapters/outbound/events/proto.go"
	errorsGo = "internal/adapters/inbound/mapper/errors.go"
)

// inModule returns the path of the facturation module's file rel.
func inModule(root, rel string) string {
	return filepath.Join(root, "modules", "facturation", rel)
}

// edit replaces old, which must occur exactly once in the module's file rel,
// until the end of the subtest.
func edit(t *testing.T, root, rel, old, repl string) {
	t.Helper()
	path := inModule(root, rel)
	src := readFile(t, path)
	require.Equal(t, 1, strings.Count(src, old), "%q in %s", old, rel)
	writeFile(t, path, strings.Replace(src, old, repl, 1))
	t.Cleanup(func() { writeFile(t, path, src) })
}

// insertBefore puts code on the lines above marker.
func insertBefore(t *testing.T, root, rel, marker, code string) {
	t.Helper()
	edit(t, root, rel, "\t"+marker+"\n", code+"\n\t"+marker+"\n")
}

// lineOf returns the 1-based line of the last occurrence of text.
func lineOf(t *testing.T, root, rel, text string) int {
	t.Helper()
	src := readFile(t, inModule(root, rel))
	at := strings.LastIndex(src, text)
	require.GreaterOrEqual(t, at, 0, "%q in %s", text, rel)

	return strings.Count(src[:at], "\n") + 1
}

// requireProblem expects exactly one problem, at the last occurrence of marker.
func requireProblem(t *testing.T, root, rel, marker, reason string) {
	t.Helper()
	got, marked, err := scaffold.CheckMarkers(root, "facturation")
	require.NoError(t, err)
	assert.True(t, marked)
	assert.Equal(t, []scaffold.MarkerProblem{{
		File: "modules/facturation/" + rel, Line: lineOf(t, root, rel, marker),
		Marker: strings.TrimPrefix(marker, "// mmw:"), Reason: reason,
	}}, got)
}

func requireNoProblem(t *testing.T, root, module string) {
	t.Helper()
	got, marked, err := scaffold.CheckMarkers(root, module)
	require.NoError(t, err)
	assert.True(t, marked)
	assert.Empty(t, got)
}

// stripMarkers removes every slice marker line of the module.
func stripMarkers(t *testing.T, root string) {
	t.Helper()
	for _, rel := range []string{rootGo, topicsGo, protoGo, errorsGo} {
		path := inModule(root, rel)
		var kept []string
		for l := range strings.SplitSeq(readFile(t, path), "\n") {
			if !strings.Contains(l, "// mmw:slice-") {
				kept = append(kept, l)
			}
		}
		writeFile(t, path, strings.Join(kept, "\n"))
	}
}

// allMissing is what an aggregate-ready gRPC module without any marker gives.
func allMissing() []scaffold.MarkerProblem {
	missing := func(rel, marker string) scaffold.MarkerProblem {
		return scaffold.MarkerProblem{File: "modules/facturation/" + rel, Marker: marker, Reason: "missing"}
	}

	return []scaffold.MarkerProblem{
		missing(rootGo, "slice-field"), missing(rootGo, "slice-wire"), missing(rootGo, "slice-handler"),
		missing(topicsGo, "slice-topic"), missing(protoGo, "slice-event"), missing(errorsGo, "slice-error"),
	}
}

func TestMarkerProblemString(t *testing.T) {
	p := scaffold.MarkerProblem{File: "a/b.go", Line: 12, Marker: "slice-wire", Reason: "missing"}
	t.Run("with a line", func(t *testing.T) { assert.Equal(t, "a/b.go:12: slice-wire: missing", p.String()) })
	p.Line = 0
	t.Run("without a line", func(t *testing.T) { assert.Equal(t, "a/b.go: slice-wire: missing", p.String()) })
}

// TestCheckMarkersShapes guards the anti-goal: what mmw generates and wires
// must pass, so it fails when a template and the check disagree.
func TestCheckMarkersShapes(t *testing.T) {
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			dir := renderWith(t, s.vars())
			t.Run("rendered", func(t *testing.T) { requireNoProblem(t, dir, s.name) })
			wireSlice(t, dir, s.vars())
			t.Run("wired", func(t *testing.T) { requireNoProblem(t, dir, s.name) })
		})
	}
}

func TestCheckMarkersPlacement(t *testing.T) {
	const (
		field = "\t" + scaffold.MarkerField + "\n"
		wire  = "\t" + scaffold.MarkerWire + "\n"
		event = "\t" + scaffold.MarkerEvent + "\n"
	)
	root := renderWith(t, fixtureVars())

	t.Run("missing marker", func(t *testing.T) {
		edit(t, root, errorsGo, "\t"+scaffold.MarkerError+"\n", "")
		got, marked, err := scaffold.CheckMarkers(root, "facturation")
		require.NoError(t, err)
		assert.True(t, marked)
		assert.Equal(t, allMissing()[5:], got)
	})

	t.Run("missing file in a marked module", func(t *testing.T) {
		path := inModule(root, protoGo)
		src := readFile(t, path)
		require.NoError(t, os.Remove(path))
		t.Cleanup(func() { writeFile(t, path, src) })
		got, marked, err := scaffold.CheckMarkers(root, "facturation")
		require.NoError(t, err)
		assert.True(t, marked)
		assert.Equal(t, allMissing()[4:5], got)
	})

	const (
		notAlone   = "must be alone on its line"
		notComment = "must be a // comment"
		notInType  = "must be directly inside type Module struct"
		notInBody  = "must be directly inside a function body"
	)
	for _, tt := range []struct {
		name, rel, marker string
		edits             [][2]string
		reason            string // empty: no problem
		lineOf            string // text whose line replaces %d in reason
	}{
		{
			"second mention in prose", rootGo, scaffold.MarkerWire,
			[][2]string{{"\treturn m, nil\n", "\treturn m, nil\n\t// see // mmw:slice-wire above\n"}},
			"already on line %d", wire,
		},
		{
			"trailing comment", rootGo, scaffold.MarkerWire,
			[][2]string{{"\t}\n" + wire, "\t} // mmw:slice-wire\n"}},
			notAlone, "",
		},
		{
			"text before it in the comment", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, "\t// keep // mmw:slice-wire\n"}},
			notAlone, "",
		},
		{
			"only inside a block comment", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, "\t/*\n" + wire + "\t*/\n"}},
			notComment, "",
		},
		{
			"only inside a raw string", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, "\t_ = `\n" + wire + "`\n"}},
			notComment, "",
		},
		{
			"note after the marker", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, "\t// mmw:slice-wire (keep last)\n"}},
			"", "",
		},
		{
			"line directive above the marker", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, "//line other.go:1\n" + wire}},
			"", "",
		},
		{
			"field marker outside Module", rootGo, scaffold.MarkerField,
			[][2]string{{field, ""}, {"type Infrastructure struct {\n", "type Infrastructure struct {\n" + field}},
			notInType, "",
		},
		{
			"field marker in a nested struct", rootGo, scaffold.MarkerField,
			[][2]string{{field, "\topts struct {\n" + field + "\t}\n"}},
			notInType, "",
		},
		{
			"in a case", protoGo, scaffold.MarkerEvent,
			[][2]string{{event, "\tswitch event.(type) {\n\tcase nil:\n" + event + "\t}\n"}},
			notInBody, "",
		},
		{
			"in an if", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, "\tif cfg != nil {\n" + wire + "\t}\n"}},
			notInBody, "",
		},
		{
			"in a composite literal", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, ""}, {"\t\trouter: router,\n", "\t\trouter: router,\n" + wire}},
			notInBody, "",
		},
		{
			"outside any function", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, ""}, {"type Module struct {\n", wire + "type Module struct {\n"}},
			notInBody, "",
		},
		{
			"after a return", protoGo, scaffold.MarkerEvent,
			[][2]string{{event, ""}, {"\treturn nil\n", "\treturn nil\n" + event}},
			"must come before the return on line %d", "\treturn nil\n",
		},
		{
			"first and last in a function without return", protoGo, scaffold.MarkerEvent,
			[][2]string{
				{"(event domain.Event) protoreflect.ProtoMessage {", "(event domain.Event) {"},
				{"\t_ = event // keeps revive's unused-parameter quiet while no slice converts events\n", ""},
				{"\treturn nil\n", ""},
			},
			"", "",
		},
		{
			"early return in an if before", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, "\tif cfg == nil {\n\t\treturn nil, nil\n\t}\n" + wire}},
			"", "",
		},
		{
			"renamed mount", rootGo, scaffold.MarkerHandler,
			[][2]string{{"mount := func", "mountAll := func"}},
			"mount is not visible here", "",
		},
		{
			"wire marker above m", rootGo, scaffold.MarkerWire,
			[][2]string{{wire, ""}, {"\tm := &Module{\n", wire + "\tm := &Module{\n"}},
			"m is not visible here", "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, e := range tt.edits {
				edit(t, root, tt.rel, e[0], e[1])
			}
			if tt.reason == "" {
				requireNoProblem(t, root, "facturation")

				return
			}
			reason := tt.reason
			if tt.lineOf != "" {
				reason = fmt.Sprintf(reason, lineOf(t, root, tt.rel, tt.lineOf))
			}
			requireProblem(t, root, tt.rel, tt.marker, reason)
		})
	}
}

// TestCheckMarkersOrder puts code above a marker. pfserver is an unresolved
// import of the rendered file, as in a real module.
func TestCheckMarkersOrder(t *testing.T) {
	root := renderWith(t, fixtureVars())

	for _, group := range []struct {
		marker string
		rows   []struct{ code, reason string } // no reason: no problem
	}{
		{scaffold.MarkerWire, []struct{ code, reason string }{
			{"m.server = newHTTPServer(cfg, infra, m)", "m is passed to newHTTPServer"},
			{"h := newHTTPServer(cfg, infra, m).Handler()", "m is passed to newHTTPServer"},
			{"m.server = m.newHTTPServer(cfg, infra)", "m is passed to m.newHTTPServer"},
			{"build(Options{Module: m})", "m is passed to build"},
			{"build(&Options{Module: m})", "m is passed to build"},
			{"build(*m)", "m is passed to build"},
			{"build(&m)", "m is passed to build"},
			{"if cfg != nil {\nbuild(m)\n}", "m is passed to build"},
			{"fmt.Println(m.todo)", ""},
			{"fmt.Println(m.todo.Health)", ""},
			{`m.logger.Info("x")`, ""},
			{"fmt.Println(m == nil)", ""},
			{"mods = append(mods, m)", ""},
			{"{\nm := other()\nuse(m)\n}", ""},
			{"g := func() { use(m) }", ""},
		}},
		{scaffold.MarkerHandler, []struct{ code, reason string }{
			{
				"srv := pfserver.NewHTTPServer(pfserver.HTTPServerInfra{ServiceNames: names})",
				"names is passed to pfserver.NewHTTPServer",
			},
			{"i := pfserver.HTTPServerInfra{ServiceNames: names}", "names is stored in a composite literal"},
			{"i := map[string][]string{pfserver.Key: names}", "names is stored in a composite literal"},
			{"i := pfserver.HTTPServerInfra{ServiceNames: append(names, extra)}", "names is copied by append"},
			{"register(append(names, extra))", "names is copied by append"},
			{"register(names[1:])", "names is passed to register"},
			{"other = append(other, names...)", "names is copied by append"},
			{"other := append(names, extra)", "names is copied by append"},
			{"copy(dst, names)", "names is copied by copy"},
			{"infra.ServiceNames = names", "names is copied to infra.ServiceNames"},
			{"other := names", "names is copied to other"},
			{"other := (names)", "names is copied to other"},
			{"a, b := 1, names", "names is copied to b"},
			{"var other = names[1:]", "names is copied to other"},
			{"{\nnames := names\nuse()\n}", "names is copied to names"},
			{"{\nnames := append(names, extra)\nuse()\n}", "names is copied by append"},
			{"switch x {\ncase 1:\nnames := names\n}", "names is copied to names"},
			{"switch x {\ncase 1:\nvar names = names\n}", "names is copied to names"},
			{"select {\ncase <-ch:\nnames := names\n}", "names is copied to names"},
			{"for range 3 {\nregister(names)\n}", "names is passed to register"},
			{"names = append(names, register(names)...)", "names is passed to register"},
			{"names = append(names, extra)", ""},
			{`names = append([]string{"x"}, names...)`, ""},
			{"names = names[:0]", ""},
			{"_ = names", ""},
			{"p := &names", ""},
			{"addDefaults(&names)", ""},
			{"first := names[0]", ""},
			{"empty := names == nil", ""},
			{"copy(names, src)", ""},
			{"fmt.Println(len(names))", ""},
			{"fmt.Println(names[0])", ""},
			{"fmt.Println(names == nil)", ""},
			{"fmt.Println(cfg.names)", ""},
			{"i := pfserver.HTTPServerInfra{names: other}", ""},
			{"g := func() { register(names) }", ""},
			{"{\nnames := []string{}\nregister(names)\n}", ""},
			{"check(health)", ""},
		}},
	} {
		for _, row := range group.rows {
			t.Run(row.code, func(t *testing.T) {
				insertBefore(t, root, rootGo, group.marker, row.code)
				if row.reason == "" {
					requireNoProblem(t, root, "facturation")

					return
				}
				requireProblem(t, root, rootGo, group.marker, "must come before "+row.reason)
			})
		}
	}
}

func TestCheckMarkersModule(t *testing.T) {
	const (
		mapperDir = "internal/adapters/inbound/mapper"
		broken    = "func broken( {\n"
	)

	t.Run("without markers", func(t *testing.T) {
		requireUnmarked := func(t *testing.T, root string) {
			t.Helper()
			got, marked, err := scaffold.CheckMarkers(root, "facturation")
			require.NoError(t, err)
			assert.False(t, marked)
			assert.Equal(t, allMissing(), got)
		}

		t.Run("every marker is missing", func(t *testing.T) {
			root := renderWith(t, fixtureVars())
			stripMarkers(t, root)
			requireUnmarked(t, root)
		})
		t.Run("target files may be absent", func(t *testing.T) {
			root := renderWith(t, fixtureVars())
			stripMarkers(t, root)
			require.NoError(t, os.RemoveAll(inModule(root, "internal/adapters")))
			requireUnmarked(t, root)
		})
		t.Run("nothing is parsed", func(t *testing.T) {
			root := renderWith(t, fixtureVars())
			stripMarkers(t, root)
			writeFile(t, inModule(root, errorsGo), "package")
			requireUnmarked(t, root)
		})
		t.Run("a lone misspelt marker marks the module", func(t *testing.T) {
			root := renderWith(t, fixtureVars())
			stripMarkers(t, root)
			path := inModule(root, rootGo)
			writeFile(t, path, readFile(t, path)+"\n// mmw:slice-wrie\n")
			got, marked, err := scaffold.CheckMarkers(root, "facturation")
			require.NoError(t, err)
			assert.True(t, marked)
			assert.Equal(t, allMissing(), got)
		})
	})

	t.Run("errors", func(t *testing.T) {
		requireError := func(t *testing.T, root, module, want string) {
			t.Helper()
			_, _, err := scaffold.CheckMarkers(root, module)
			require.ErrorContains(t, err, want)
		}

		t.Run("a marker's file that does not parse", func(t *testing.T) {
			root := renderWith(t, fixtureVars())
			path := inModule(root, errorsGo)
			writeFile(t, path, readFile(t, path)+broken)
			requireError(t, root, "facturation", "errors.go")
		})
		t.Run("a broken file next to the marker's", func(t *testing.T) {
			root := renderWith(t, fixtureVars())
			writeFile(t, inModule(root, mapperDir+"/other.go"), "package mapper\n\n"+broken)
			requireError(t, root, "facturation", "other.go")
		})
		t.Run("a neighbour without a package clause", func(t *testing.T) {
			root := renderWith(t, fixtureVars())
			writeFile(t, inModule(root, mapperDir+"/other.go"), broken)
			requireError(t, root, "facturation", "other.go")
		})
		t.Run("an unknown module", func(t *testing.T) {
			requireError(t, renderWith(t, fixtureVars()), "absent", "absent")
		})
	})

	t.Run("ignored files", func(t *testing.T) {
		root := renderWith(t, fixtureVars())
		mapper := inModule(root, mapperDir)

		t.Run("helper of another package", func(t *testing.T) {
			writeFile(t, filepath.Join(mapper, "gen.go"), "//go:build ignore\n\npackage main\n\n"+broken)
			requireNoProblem(t, root, "facturation")
		})
		t.Run("editor leftovers", func(t *testing.T) {
			writeFile(t, filepath.Join(mapper, "_old.go"), broken)
			require.NoError(t, os.Symlink("user@host.1234", filepath.Join(mapper, ".#errors.go")))
			requireNoProblem(t, root, "facturation")
		})
		t.Run("broken test file", func(t *testing.T) {
			writeFile(t, filepath.Join(mapper, "x_test.go"), "package mapper\n\n"+broken)
			requireNoProblem(t, root, "facturation")
		})
	})
}
