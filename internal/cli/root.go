// Package cli builds xilo's cobra command tree.
package cli

import "github.com/spf13/cobra"

var configPath string

// Root returns the top-level `xilo` command.
func Root() *cobra.Command {
	root := &cobra.Command{
		Use:           "xilo",
		Short:         "Self-hosted Nix binary cache",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&configPath, "config", "",
		"path to config YAML (env XILO_CONFIG; default: the first of ./"+localConfigFile+", the user's and "+systemConfigFile+")")
	root.AddCommand(
		serveCmd(), pushCmd(), watchCmd(),
		loginCmd(), useCmd(), statusCmd(),
		cacheCmd(), tokenCmd(), gcCmd(), fsckCmd(),
	)
	return root
}
