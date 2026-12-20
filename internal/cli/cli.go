// Package cli implements the proxy command line.
package cli

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

const (
	exitError = 1
	exitUsage = 2
)

// Build identifies the running binary.
type Build struct {
	Version string
	Commit  string
}

// flagError marks a flag parsing failure so Run can exit with exitUsage.
type flagError struct{ err error }

func (e *flagError) Error() string { return e.err.Error() }
func (e *flagError) Unwrap() error { return e.err }

// Run executes the CLI and returns its exit code.
func Run(args []string, build Build) int {
	root := Root(build)
	root.SetArgs(prepareArgs(root, args))
	cmd, err := root.ExecuteC()
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, err)
	var fe *flagError
	if errors.As(err, &fe) {
		fmt.Fprint(os.Stderr, cmd.UsageString())
		return exitUsage
	}
	return exitError
}

// Root returns the full command tree. The root command is serve, so proxy
// with no command starts the server.
func Root(build Build) *cobra.Command {
	root := newServeCmd(build)
	root.Use = "proxy"
	root.Short = "Package registry caching proxy"
	root.Long = "git-pkgs proxy caches package artifacts from upstream registries.\n\n" +
		"With no command, proxy runs serve.\n\n" + serveEnvHelp
	root.SilenceErrors = true
	root.SilenceUsage = true
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &flagError{err: err}
	})
	root.AddCommand(
		newConfigCmd(),
		newControlCmd("status", "Show the running proxy and active configuration"),
		newControlCmd("quit", "Drain requests and shut down the proxy"),
		newControlCmd("reopen", "Reopen the access log after rotation"),
		newControlCmd("reload", "Reload the denylist, cooldown rules and upstream credentials"),
		newServeCmd(build),
		newStatsCmd(),
		newMirrorCmd(),
		newGitCmd(),
		newHostedCmd(os.Getenv, os.Stdout, &http.Client{Timeout: hostedClientTimeout}),
	)
	// Registered here so the man page generator sees it too.
	root.InitDefaultCompletionCmd()
	return root
}

// prepareArgs rewrites single-dash long flags to the two-dash form cobra
// parses. It follows command words the way cobra does, so the value after a
// flag of the selected command is copied through untouched.
func prepareArgs(root *cobra.Command, args []string) []string {
	cmd, descend := root, true

	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(out, args[i:]...)
		}
		name := longFlagName(arg)
		if configShortFlag(cmd, arg, name) {
			if strings.TrimLeft(arg[1:], "tTq") == "c" && i+1 < len(args) {
				i++
				arg += "=" + args[i]
			}
			out = append(out, arg)
			continue
		}
		if name == "" {
			out = append(out, arg)
			if descend && !strings.HasPrefix(arg, "-") {
				next := subcommand(cmd, arg)
				descend = next != nil
				if descend {
					cmd = next
				}
			}
			continue
		}
		out = append(out, "--"+strings.TrimLeft(arg, "-"))
		f := cmd.Flags().Lookup(name)
		takesValue := f != nil && f.NoOptDefVal == "" && !strings.Contains(arg, "=")
		if takesValue && i+1 < len(args) {
			i++
			out = append(out, args[i])
		}
	}
	return out
}

func subcommand(cmd *cobra.Command, name string) *cobra.Command {
	for _, sub := range cmd.Commands() {
		if sub.Name() == name || sub.HasAlias(name) {
			return sub
		}
	}
	return nil
}

// Keep short flags and groups such as -tq for Cobra.
func longFlagName(arg string) string {
	rest, ok := strings.CutPrefix(arg, "-")
	if !ok {
		return ""
	}
	rest, doubleDash := strings.CutPrefix(rest, "-")
	name, _, _ := strings.Cut(rest, "=")
	if !doubleDash && (len(name) == 1 || strings.Trim(name, "tTq") == "") {
		return ""
	}
	return name
}

// Legacy long flags like -config take precedence over attached -c values.
func configShortFlag(cmd *cobra.Command, arg, name string) bool {
	if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "--") || cmd.Flags().Lookup(name) != nil {
		return false
	}
	group := strings.TrimLeft(arg[1:], "tTq")
	return strings.HasPrefix(group, "c") && cmd.Flags().ShorthandLookup("c") != nil
}
