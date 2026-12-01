package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/git-pkgs/proxy/internal/handler"
)

const (
	defaultProxyURL     = "http://localhost:8080"
	hostedTokenEnv      = "PROXY_HOSTED_TOKEN"
	hostedClientTimeout = 10 * time.Minute

	pushArgCount      = 4 // ecosystem, name, version, file
	listArgCount      = 2 // ecosystem, name
	deleteArgCount    = 3 // ecosystem, name, version
	deleteMaxArgCount = 4 // ecosystem, name, version, file for generic files
	tablePadding      = 2
)

// hostedArtifact mirrors the JSON the /api/hosted endpoints return.
type hostedArtifact struct {
	Version  string    `json:"version"`
	Filename string    `json:"filename"`
	SHA256   string    `json:"sha256"`
	Size     int64     `json:"size"`
	PushedAt time.Time `json:"pushed_at"`
}

type hostedPushResponse struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
	hostedArtifact
}

type hostedListResponse struct {
	Ecosystem string           `json:"ecosystem"`
	Name      string           `json:"name"`
	Artifacts []hostedArtifact `json:"artifacts"`
}

type hostedCommand struct {
	proxyURL string
	usage    string
	getenv   func(string) string
	stdout   io.Writer
	client   *http.Client
}

// newHostedSubcommand builds one proxy hosted subcommand, which takes
// between minArgs and maxArgs positional arguments.
func newHostedSubcommand(c hostedCommand, name, argsUsage, summary string, minArgs, maxArgs int,
	run func(*hostedCommand, []string) error) *cobra.Command {
	c.usage = "proxy hosted " + name + " [-url URL] " + argsUsage
	cmd := &cobra.Command{
		Use:   name + " " + argsUsage,
		Short: summary,
		Args: func(_ *cobra.Command, args []string) error {
			if n := len(args); n < minArgs || n > maxArgs {
				return fmt.Errorf("usage: %s", c.usage)
			}
			return nil
		},
		RunE: func(_ *cobra.Command, args []string) error {
			if c.proxyURL == "" {
				c.proxyURL = c.getenv("PROXY_URL")
			}
			if c.proxyURL == "" {
				c.proxyURL = defaultProxyURL
			}
			return run(&c, args)
		},
	}
	cmd.Flags().StringVar(&c.proxyURL, "url", "", "Proxy URL (default $PROXY_URL, or "+defaultProxyURL+")")
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return fmt.Errorf("%w\nusage: %s", err, c.usage)
	})
	return cmd
}

func (c *hostedCommand) endpoint(ecosystem, name string, version ...string) string {
	segments := []string{url.PathEscape(ecosystem)}
	for segment := range strings.SplitSeq(name, "/") {
		segments = append(segments, url.PathEscape(segment))
	}
	for _, v := range version {
		segments = append(segments, url.PathEscape(v))
	}
	return strings.TrimSuffix(c.proxyURL, "/") + "/api/hosted/" + strings.Join(segments, "/")
}

func hostedToken(getenv func(string) string) (string, error) {
	token := getenv(hostedTokenEnv)
	if token == "" {
		return "", fmt.Errorf("%s must be set to the proxy's hosted.token", hostedTokenEnv)
	}
	return token, nil
}

func pushHosted(cmd *hostedCommand, positional []string) error {
	token, err := hostedToken(cmd.getenv)
	if err != nil {
		return err
	}
	ecosystem, name, version, path := positional[0], positional[1], positional[2], positional[3]

	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	// The proxy checks the upload against this, so a truncated or corrupted
	// transfer is refused rather than stored.
	digest := sha256.New()
	size, err := io.Copy(digest, file)
	if err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}

	segments := []string{version}
	if handler.HostedFileInPath(ecosystem) {
		segments = append(segments, filepath.Base(path))
	}
	endpoint := cmd.endpoint(ecosystem, name, segments...) + "?sha256=" + hex.EncodeToString(digest.Sum(nil))
	req, err := http.NewRequest(http.MethodPut, endpoint, file)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	// The proxy refuses an existing file or a bad token before reading the
	// body, so the file is only uploaded once it would be accepted.
	req.Header.Set("Expect", "100-continue")

	var pushed hostedPushResponse
	if err := doHosted(cmd.client, req, http.StatusCreated, &pushed); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.stdout, "pushed %s %s@%s as %s (%d bytes, sha256 %s)\n",
		pushed.Ecosystem, pushed.Name, pushed.Version, pushed.Filename, pushed.Size, pushed.SHA256)
	return err
}

func listHosted(cmd *hostedCommand, positional []string) error {
	req, err := http.NewRequest(http.MethodGet, cmd.endpoint(positional[0], positional[1]), nil)
	if err != nil {
		return err
	}

	var listed hostedListResponse
	if err := doHosted(cmd.client, req, http.StatusOK, &listed); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(cmd.stdout, 0, 0, tablePadding, ' ', 0)
	_, _ = fmt.Fprintln(tw, "VERSION\tFILENAME\tSIZE\tSHA256\tPUSHED")
	for _, a := range listed.Artifacts {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", a.Version, a.Filename, a.Size, a.SHA256, a.PushedAt.Format(time.RFC3339))
	}
	return tw.Flush()
}

func deleteHosted(cmd *hostedCommand, positional []string) error {
	if len(positional) > deleteArgCount && !handler.HostedFileInPath(positional[0]) {
		return fmt.Errorf("only generic files can be deleted one at a time\nusage: %s", cmd.usage)
	}
	token, err := hostedToken(cmd.getenv)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodDelete, cmd.endpoint(positional[0], positional[1], positional[2:]...), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	if err := doHosted(cmd.client, req, http.StatusNoContent, nil); err != nil {
		return err
	}
	deleted := positional[1] + "@" + positional[2]
	if len(positional) > deleteArgCount {
		deleted += " " + positional[deleteArgCount]
	}
	_, err = fmt.Fprintf(cmd.stdout, "deleted %s %s\n", positional[0], deleted)
	return err
}

// doHosted sends req and decodes a successful response into out. Any other
// status is returned as an error carrying the server's message.
func doHosted(client *http.Client, req *http.Request, wantStatus int, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != wantStatus {
		var apiErr struct {
			Message string `json:"message"`
		}
		if json.NewDecoder(resp.Body).Decode(&apiErr) == nil && apiErr.Message != "" {
			return fmt.Errorf("%s %s: %s (%s)", req.Method, req.URL.Path, apiErr.Message, resp.Status)
		}
		return fmt.Errorf("%s %s: %s", req.Method, req.URL.Path, resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

const hostedUsage = "usage: proxy hosted <push|list|delete> [flags] ...\n\n" +
	"  push     Push a package archive to the proxy\n" +
	"  list     List pushed package archives\n" +
	"  delete   Delete a pushed version, or one generic file of it"

// newHostedCmd builds proxy hosted, which works against the /api/hosted
// endpoints of a running proxy.
func newHostedCmd(getenv func(string) string, stdout io.Writer, client *http.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hosted",
		Short: "Push, list or delete packages on a running proxy",
		Args:  cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New(hostedUsage)
			}
			return fmt.Errorf("unknown hosted command %q\n%s", args[0], hostedUsage)
		},
	}
	c := hostedCommand{getenv: getenv, stdout: stdout, client: client}
	cmd.AddCommand(
		newHostedSubcommand(c, "push", "<ecosystem> <name> <version> <file>",
			"Push a package archive to the proxy", pushArgCount, pushArgCount, pushHosted),
		newHostedSubcommand(c, "list", "<ecosystem> <name>",
			"List pushed package archives", listArgCount, listArgCount, listHosted),
		newHostedSubcommand(c, "delete", "<ecosystem> <name> <version> [file]",
			"Delete a pushed version, or one generic file of it", deleteArgCount, deleteMaxArgCount, deleteHosted),
	)
	return cmd
}
