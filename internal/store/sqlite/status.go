package sqlite

import (
	"context"
	"fmt"
	"os"
	"sort"

	"go.urandom.ca/stagehand/internal/store"
)

// Status describes the database without modifying it, including when the schema is a version
// this binary could not migrate. That's the point: being able to inspect a database you
// cannot open for use is what makes a version mismatch diagnosable.
func (s *Store) Status(ctx context.Context) (*store.Info, error) {
	version, err := schemaVersion(ctx, s.reader)
	if err != nil {
		return nil, err
	}
	latest, err := latestVersion()
	if err != nil {
		return nil, err
	}

	var appID int64
	if err := s.reader.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return nil, fmt.Errorf("reading application_id: %w", err)
	}
	identity := ""
	if appID == ApplicationID {
		identity = "stagehand"
	}

	info := &store.Info{
		Backend:       backendName,
		Location:      s.path,
		Identity:      identity,
		SchemaVersion: version,
		LatestVersion: latest,
		Details: map[string]any{
			"application_id": fmt.Sprintf("%#08x", appID),
		},
	}

	// The main file only. WAL and shm sizes fluctuate with checkpointing and would make the
	// number look unstable for no benefit.
	if fi, err := os.Stat(s.path); err == nil {
		size := fi.Size()
		info.SizeBytes = &size
	}

	for _, pragma := range []string{"journal_mode", "foreign_keys", "page_size"} {
		var value any
		if err := s.reader.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&value); err != nil {
			return nil, fmt.Errorf("reading %s: %w", pragma, err)
		}
		info.Details[pragma] = value
	}

	counts, err := s.rowCounts(ctx)
	if err != nil {
		return nil, err
	}
	info.RowCounts = counts
	return info, nil
}

// rowCounts counts every table. Full scans, but this runs from a diagnostic command rather
// than anything hot.
func (s *Store) rowCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.reader.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning table name: %w", err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	sort.Strings(tables)

	counts := make(map[string]int64, len(tables))
	for _, table := range tables {
		// Table names come from sqlite_master rather than user input, and cannot be bound as
		// a parameter. Quoted anyway so an unusual name can't change the statement.
		var n int64
		query := fmt.Sprintf(`SELECT count(*) FROM %q`, table)
		if err := s.reader.QueryRowContext(ctx, query).Scan(&n); err != nil {
			return nil, fmt.Errorf("counting %s: %w", table, err)
		}
		counts[table] = n
	}
	return counts, nil
}
