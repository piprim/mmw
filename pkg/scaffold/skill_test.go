package scaffold_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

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
