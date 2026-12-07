// Command proxy-worker writes the fixed registry documents for a Worker build.
package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/git-pkgs/proxy/internal/protocol"
)

func main() {
	base := strings.TrimRight(os.Getenv("PUBLIC_BASE_URL"), "/")
	if base == "" {
		fmt.Println("{}")
		return
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		fmt.Fprintln(os.Stderr, "PUBLIC_BASE_URL must be a public HTTP URL")
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(protocol.StaticDocuments(base)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
