package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Check or print the server configuration"}
	opts := &serveOptions{test: true}

	test := &cobra.Command{
		Use: "test", Aliases: []string{"validate"}, Short: "Check configuration without starting the server",
		Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error { return inspectConfig(opts) },
	}
	opts.addFlags(test)
	dumpOpts := &serveOptions{dump: true}
	dump := &cobra.Command{
		Use: "dump", Short: "Print the validated configuration as redacted JSON",
		Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error { return inspectConfig(dumpOpts) },
	}
	dumpOpts.addFlags(dump)
	cmd.AddCommand(test, dump, newControlCmd("diff", "Compare the running configuration with the file on disk"))
	return cmd
}

func inspectConfig(opts *serveOptions) error {
	cfg, err := loadServeConfig(opts, true)
	if err != nil {
		return err
	}
	if !opts.quiet {
		printEnvWarnings(cfg)
		for _, w := range cfg.Warnings() {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		if opts.storagePath != "" || os.Getenv("PROXY_STORAGE_PATH") != "" || cfg.UsesStoragePath() {
			fmt.Fprintln(os.Stderr, "warning: storage.path is deprecated, use storage.url with file://")
		}
	}
	if opts.dump {
		return cfg.WriteRedacted(os.Stdout)
	}
	if !opts.quiet {
		fmt.Fprintln(os.Stderr, "configuration is valid")
	}
	return nil
}
