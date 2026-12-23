package check

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/piprim/mmw/pkg/scaffold"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const errorsGo = "modules/facturation/internal/adapters/inbound/mapper/errors.go"

func write(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// newRepo makes a repository with a generated module, facturation, and one
// without markers, auth. It becomes the working directory.
func newRepo(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, "go.work"), "go 1.27\n")
	require.NoError(t, scaffold.Render(scaffold.ModuleFS(), root, map[string]any{
		"Name": "facturation", "Entity": "facture", "CreateTable": true,
		"Database": true, "Shape": "aggregate", "Grpc": true,
		"ModulePath": "ovya.fr/rcv/facturation", "OrgPrefix": "ovya.fr/rcv",
		"ContractsPath": "ovya.fr/rcv/contracts", "PlatformPath": "github.com/piprim/mmw",
		"TimestampCreate": "20261013120100", "TimestampSeed": "20261013120200",
	}))
	write(t, filepath.Join(root, "modules", "auth", "auth.go"), "package auth\n")
	write(t, filepath.Join(root, "modules", "auth", "go.mod"), "module x/auth\n")
	t.Chdir(root)
}

// removeErrorMarker breaks the facturation module; the working directory is
// the repository root.
func removeErrorMarker(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(errorsGo)
	require.NoError(t, err)
	require.Contains(t, string(data), scaffold.MarkerError)
	write(t, errorsGo, strings.Replace(string(data), "\t"+scaffold.MarkerError+"\n", "", 1))
}

func runCheck(args ...string) (stdout string, err error) {
	var out bytes.Buffer
	cmd := NewCmd()
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err = cmd.Execute()

	return out.String(), err
}

func TestMarkersCmd(t *testing.T) {
	const errorMissing = errorsGo + ": slice-error: missing\n"

	t.Run("all modules", func(t *testing.T) {
		newRepo(t)
		out, err := runCheck("markers")
		require.NoError(t, err)
		assert.Equal(t, "auth: no markers, skipped\nfacturation: ok\n", out)
	})

	for name, arg := range map[string]string{
		"one module by name": "facturation",
		"one module by path": "modules/facturation/",
	} {
		t.Run(name, func(t *testing.T) {
			newRepo(t)
			out, err := runCheck("markers", arg)
			require.NoError(t, err)
			assert.Equal(t, "facturation: ok\n", out)
		})
	}

	t.Run("from inside the module", func(t *testing.T) {
		newRepo(t)
		t.Chdir("modules/facturation")
		out, err := runCheck("markers", ".")
		require.NoError(t, err)
		assert.Equal(t, "facturation: ok\n", out)
	})

	t.Run("named module without markers", func(t *testing.T) {
		newRepo(t)
		out, err := runCheck("markers", "auth")
		require.EqualError(t, err, "markers: 5 problem(s) found")
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		require.Len(t, lines, 5)
		assert.Equal(t, "modules/auth/auth.go: slice-field: missing", lines[0])
		for _, l := range lines {
			assert.True(t, strings.HasSuffix(l, ": missing"), l)
		}
	})

	t.Run("a problem", func(t *testing.T) {
		newRepo(t)
		removeErrorMarker(t)
		out, err := runCheck("markers")
		require.EqualError(t, err, "markers: 1 problem(s) found")
		assert.Equal(t, "auth: no markers, skipped\n"+errorMissing, out)
	})

	t.Run("a problem, from inside the module", func(t *testing.T) {
		newRepo(t)
		removeErrorMarker(t)
		t.Chdir("modules/facturation")
		out, err := runCheck("markers", ".")
		require.Error(t, err)
		assert.Equal(t, errorMissing, out)
	})

	t.Run("unknown module", func(t *testing.T) {
		newRepo(t)
		out, err := runCheck("markers", "absent")
		require.ErrorContains(t, err, "absent")
		assert.Empty(t, out)
	})

	t.Run("a broken module does not hide the others", func(t *testing.T) {
		newRepo(t)
		write(t, "modules/broken/broken.go", "package broken\n\n"+scaffold.MarkerField+"\nfunc broken( {\n")
		write(t, "modules/broken/go.mod", "module x/broken\n")
		out, err := runCheck("markers")
		require.ErrorContains(t, err, "broken.go")
		assert.Equal(t, "auth: no markers, skipped\nfacturation: ok\n", out)
	})

	t.Run("two arguments", func(t *testing.T) {
		newRepo(t)
		_, err := runCheck("markers", "a", "b")
		require.ErrorContains(t, err, "accepts at most 1 arg")
	})
}
