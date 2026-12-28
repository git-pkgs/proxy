package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func logLines(t *testing.T, buf *bytes.Buffer) []string {
	t.Helper()
	out := strings.TrimSuffix(buf.String(), "\n")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func TestJournalLoggerPrefixesEachLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf, "debug", "text", true)

	logger.Error("e")
	logger.Warn("w")
	logger.Info("i")
	logger.Debug("d")

	lines := logLines(t, &buf)
	want := []string{"<3>time=", "<4>time=", "<6>time=", "<7>time="}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(want), buf.String())
	}
	for i, prefix := range want {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Errorf("line %d = %q, want prefix %q", i, lines[i], prefix)
		}
	}
}

func TestJournalLoggerKeepsPrefixOnDerivedLoggers(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf, "info", "text", true).With("ecosystem", "npm").WithGroup("req")

	logger.Warn("slow", "path", "/x")

	lines := logLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1:\n%s", len(lines), buf.String())
	}
	if !strings.HasPrefix(lines[0], "<4>time=") {
		t.Errorf("line = %q, want prefix <4>", lines[0])
	}
	for _, attr := range []string{"ecosystem=npm", "req.path=/x"} {
		if !strings.Contains(lines[0], attr) {
			t.Errorf("line = %q, want it to contain %q", lines[0], attr)
		}
	}
}

func TestJournalLoggerHonoursLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf, "warn", "text", true)

	logger.Info("dropped")
	logger.Error("kept")

	lines := logLines(t, &buf)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "<3>") {
		t.Errorf("got %q, want one <3> line", lines)
	}
}

func TestJournalLoggerJSONStaysParseableAfterPrefix(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf, "info", "json", true)

	logger.Error("boom", "code", 502)

	lines := logLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1:\n%s", len(lines), buf.String())
	}
	payload, ok := strings.CutPrefix(lines[0], "<3>")
	if !ok {
		t.Fatalf("line = %q, want prefix <3>", lines[0])
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(payload), &record); err != nil {
		t.Fatalf("payload after prefix is not JSON: %v\n%s", err, payload)
	}
	if record["level"] != "ERROR" || record["msg"] != "boom" {
		t.Errorf("record = %v", record)
	}
}

func TestLoggerHasNoPrefixOutsideJournal(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf, "info", "text", false)

	logger.Error("e")

	if !strings.HasPrefix(buf.String(), "time=") {
		t.Errorf("output = %q, want it to start with time=", buf.String())
	}
}
