package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/liustack/sqlite/internal/csqlite"
)

func TestZZNoArgPragmas(t *testing.T) {
	c, err := csqlite.Open(filepath.Join(t.TempDir(), "x.db"), csqlite.OpenReadWrite|csqlite.OpenCreate|csqlite.OpenNoMutex, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Exec("PRAGMA journal_mode=WAL; CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	s, _, err := c.Prepare("SELECT name FROM pragma_pragma_list")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for {
		row, err := s.Step()
		if err != nil || !row {
			break
		}
		n, _ := s.ColumnText(0)
		names = append(names, n)
	}
	s.Finalize()
	for _, n := range names {
		p, _, err := c.Prepare("PRAGMA " + n)
		if err != nil {
			t.Logf("%s: prepare error %v", n, err)
			continue
		}
		if p == nil {
			continue
		}
		if !p.ReadOnly() {
			t.Logf("NOT READONLY: %s", n)
		}
		p.Finalize()
	}
}
