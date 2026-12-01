// Writes a man page for proxy and each subcommand to ./man/. goreleaser
// runs it as a before: hook so release archives ship current pages.
//
//	go run ./scripts/generate-man
package main

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra/doc"

	"github.com/git-pkgs/proxy/internal/cli"
)

const dirPerm = 0o755

func main() {
	if err := os.MkdirAll("man", dirPerm); err != nil {
		log.Fatal(err)
	}

	date, err := buildDate()
	if err != nil {
		log.Fatal(err)
	}
	header := &doc.GenManHeader{
		Section: "1",
		Date:    &date,
		Source:  "proxy",
		Manual:  "Proxy Manual",
	}

	root := cli.Root(cli.Build{})
	root.DisableAutoGenTag = true
	if err := doc.GenManTree(root, header, "man"); err != nil {
		log.Fatal(err)
	}
}

// UTC so the header date does not depend on the build machine's timezone.
func buildDate() (time.Time, error) {
	epoch := os.Getenv("SOURCE_DATE_EPOCH")
	if epoch == "" {
		return time.Now().UTC(), nil
	}
	seconds, err := strconv.ParseInt(epoch, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid SOURCE_DATE_EPOCH: %w", err)
	}
	return time.Unix(seconds, 0).UTC(), nil
}
