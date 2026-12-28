//go:build !unix

package cli

import "os"

func isJournalStream(*os.File, string) bool { return false }
