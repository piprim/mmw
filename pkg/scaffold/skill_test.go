package scaffold_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/piprim/mmw/pkg/scaffold"
	"github.com/stretchr/testify/require"
)

// TestRenderDump renders every shape of the matrix into $SCAFFOLD_RENDER_TO,
// one folder per shape, so an eval run has a neutral code base to work on.
func TestRenderDump(t *testing.T) {
	root := os.Getenv("SCAFFOLD_RENDER_TO")
	if root == "" {
		t.Skip("SCAFFOLD_RENDER_TO not set")
	}
	for _, s := range shapes {
		t.Run(s.String(), func(t *testing.T) {
			name := fmt.Sprintf("%s-%s-%s-db%t-grpc%t", s.name, s.entity, s.shape, s.database, s.grpc)
			dir := filepath.Join(root, name)
			require.NoError(t, renderBoth(dir, s.vars()))
			t.Run("wire the slice at the markers", func(t *testing.T) {
				wireSlice(t, dir, s.vars())
			})
			if s.shape != scaffold.ShapeGateway {
				t.Run("list the table for bungen", func(t *testing.T) {
					ok, err := scaffold.AppendBungenTable(filepath.Join(dir, "modules", s.name, "mise.toml"), s.name+"."+s.entity)
					require.NoError(t, err)
					require.True(t, ok, "mise.toml has no bungen -t list to extend")
				})
			}
		})
	}
}

// TestSkillCoherence ties the hexago-ddd skill to the templates: every
// directory its layer map names must be rendered by some shape, or be one of
// the packages a slice adds by hand.
func TestSkillCoherence(t *testing.T) {
	data, err := os.ReadFile("../../plugin/skills/hexago-ddd/SKILL.md")
	require.NoError(t, err)
	text := string(data)

	t.Run("SKILL.md is under 20000 bytes", func(t *testing.T) {
		require.Less(t, len(data), 20000)
	})

	t.Run("description is at most 1536 characters", func(t *testing.T) {
		m := regexp.MustCompile(`(?m)^description:\s*(.*)$`).FindStringSubmatch(text)
		require.NotNil(t, m, "no description in the frontmatter")
		t.Run("is a single-line value", func(t *testing.T) {
			// A YAML block scalar (> or |) would leave only its indicator on
			// this line, and the length check below would measure nothing.
			v := strings.TrimSpace(m[1])
			require.NotEmpty(t, v)
			require.NotContains(t, []string{">", "|"}, v[:1], "description is a block scalar: the length check needs a single-line value")
		})
		require.LessOrEqual(t, utf8.RuneCountInString(m[1]), 1536)
	})

	paths := layerMapPaths(t, text)

	t.Run("layer map names at least 10 directories", func(t *testing.T) {
		require.GreaterOrEqual(t, len(paths), 10)
	})

	t.Run("every backticked path of column 1 starts with internal/", func(t *testing.T) {
		for _, p := range paths {
			require.True(t, strings.HasPrefix(p, "internal/"), "not a full module path: %q", p)
		}
	})

	known := map[string]bool{
		"internal/domain/vo":               true,
		"internal/application/dto":         true,
		"internal/adapters/inbound/events": true,
	}
	for _, s := range shapes {
		mod := filepath.Join(renderWith(t, s.vars()), "modules", s.name)
		require.NoError(t, filepath.WalkDir(mod, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				rel, _ := filepath.Rel(mod, path)
				known[filepath.ToSlash(rel)] = true
			}

			return err
		}))
	}

	for _, p := range paths {
		t.Run("layer map path "+p+" exists", func(t *testing.T) {
			dir := p
			if i := strings.Index(dir, "<"); i >= 0 {
				dir = dir[:i]
			}
			dir = strings.TrimSuffix(dir, "/")
			require.True(t, known[dir], "%q (as %q) is rendered by no shape and is not a hand-added package", p, dir)
		})
	}
}

// layerMapPaths returns the backticked entries of the first column of the
// table under "## Layer map".
func layerMapPaths(t *testing.T, text string) []string {
	t.Helper()
	_, section, found := strings.Cut(text, "\n## Layer map\n")
	require.True(t, found, "no ## Layer map heading")
	tick := regexp.MustCompile("`([^`]+)`")
	var paths []string
	inTable := false
	for _, line := range strings.Split(section, "\n") {
		if !strings.HasPrefix(line, "|") {
			if inTable {
				break
			}

			continue
		}
		inTable = true
		cells := strings.Split(line, "|")
		if len(cells) < 2 {
			continue
		}
		for _, m := range tick.FindAllStringSubmatch(cells[1], -1) {
			paths = append(paths, m[1])
		}
	}

	return paths
}
