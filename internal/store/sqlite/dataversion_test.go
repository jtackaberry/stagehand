package sqlite

import (
	"context"
	"database/sql"
	"testing"
)

// DataVersion moves when another connection commits, which is how the web UI notices the
// CLI's changes, and stays put for the store's own writes, so it never echoes them.
func TestDataVersion(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	read := func() int64 {
		t.Helper()
		v, err := st.DataVersion(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := read()
	if err := st.SetSetting(ctx, "misc.loglevel", []byte(`"debug"`)); err != nil {
		t.Fatal(err)
	}
	if v := read(); v != before {
		t.Errorf("our own write moved data_version from %d to %d", before, v)
	}

	other, err := sql.Open("sqlite", dsn(st.path))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec(`INSERT INTO settings (key, value) VALUES ('misc.language', '"en"')`); err != nil {
		t.Fatal(err)
	}
	if v := read(); v == before {
		t.Error("another connection's write left data_version alone")
	}
}
