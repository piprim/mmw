package check

import (
	"errors"
	"fmt"
	"io"

	"github.com/piprim/mmw/pkg/platform"
	"github.com/piprim/mmw/pkg/scaffold"
	"github.com/spf13/cobra"
)

func NewMarkersCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "markers [MODULE]",
		Short: "Check the slice markers of one module, or of all",
		Long: `Tells whether a module carries every // mmw:slice-* marker, well placed, so
"mmw new slice" can wire an entity into it. MODULE is a name or a path.

Without a module, checks them all and skips those without any marker.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}

			return runMarkers(cmd.OutOrStdout(), platform.RootRepo(), arg)
		},
	}
}

func runMarkers(out io.Writer, root, arg string) error {
	name, err := scaffold.ModuleName(arg)
	if err != nil {
		return fmt.Errorf("markers: %w", err)
	}
	modules := []string{name}
	if name == "" {
		if modules, err = scaffold.ListModules(root); err != nil {
			return fmt.Errorf("markers: %w", err)
		}
	}

	var errs []error // a broken module does not hide the others
	count := 0
	for _, module := range modules {
		problems, marked, err := scaffold.CheckMarkers(root, module)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !marked && name == "":
			fmt.Fprintf(out, "%s: no markers, skipped\n", module)
		case len(problems) == 0:
			fmt.Fprintf(out, "%s: ok\n", module)
		default:
			count += len(problems)
			for _, p := range problems {
				fmt.Fprintln(out, p)
			}
		}
	}
	if count > 0 {
		errs = append(errs, fmt.Errorf("markers: %d problem(s) found", count))
	}

	return errors.Join(errs...)
}
