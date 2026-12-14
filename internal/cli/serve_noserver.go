//go:build noserver

package cli

import (
	"errors"

	"github.com/spf13/cobra"
)

func serveCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "serve",
		Short:  "Run the cache server (unavailable in this build)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return errors.New("this is a client-only xilo build; install the full package to run the server")
		},
	}
}
