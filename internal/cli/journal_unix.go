//go:build unix

package cli

import (
	"fmt"
	"os"
	"syscall"
)

// isJournalStream reports whether f is the stream systemd connected to the
// journal. systemd sets JOURNAL_STREAM to that stream's device and inode
// numbers, and the variable is inherited by child processes whose stderr may
// point elsewhere, so the numbers are compared with f's own.
func isJournalStream(f *os.File, journalStream string) bool {
	if journalStream == "" {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino) == journalStream
}
