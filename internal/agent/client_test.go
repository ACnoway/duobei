package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJournalBoundaries(t *testing.T) {
	c := &Client{Cfg: Config{StateDir: t.TempDir()}}
	outside := filepath.Join(c.Cfg.StateDir, "identity.json")
	if err := os.WriteFile(outside, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	valid := journalEntry{AttemptID: "att_1-a", State: "running"}
	if err := c.writeJournal(valid); err != nil {
		t.Fatal(err)
	}
	ids := []string{"", "../identity", `..\identity`, "a/b", strings.Repeat("a", 65)}
	if os.Symlink(outside, filepath.Join(c.journalDir(), "link.json")) == nil {
		ids = append(ids, "link")
	}
	for _, id := range ids {
		if c.writeJournal(journalEntry{AttemptID: id}) == nil {
			t.Errorf("accepted write %q", id)
		}
		if _, err := c.readJournal(id); err == nil {
			t.Errorf("accepted read %q", id)
		}
		c.deleteJournal(id)
	}
	if raw, err := os.ReadFile(outside); err != nil || string(raw) != "unchanged" {
		t.Fatalf("identity file changed: %v", err)
	}
	if items := c.loadJournalItems(); len(items) != 1 || items[0].AttemptID != valid.AttemptID {
		t.Fatalf("unexpected journal: %+v", items)
	}
	c.deleteJournal(valid.AttemptID)
	if len(c.loadJournalItems()) != 0 {
		t.Fatal("journal was not cleared")
	}
}
