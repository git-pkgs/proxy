package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/gitcache"
)

// cacheDirArgs are the name and URL of an upstream.git entry.
const cacheDirArgs = 2

func newGitCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "git", Short: "Work with the git repository cache"}
	cmd.AddCommand(&cobra.Command{
		Use:   "cache-dir <name> <url>",
		Short: "Print the git.cache_dir directory of an upstream.git entry",
		Long: "Print the name of the directory under git.cache_dir that holds the repositories " +
			"of the upstream.git entry called name at url. Give url as the configuration writes it.",
		Args: cobra.ExactArgs(cacheDirArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, url := args[0], args[1]
			upstream := config.UpstreamConfig{Git: map[string]config.GitUpstream{name: {URL: url}}}
			if err := upstream.Validate(); err != nil {
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), gitcache.UpstreamDir(name, url))
			return err
		},
	})
	return cmd
}
