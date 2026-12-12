-- The other titles providers list a series under (aliases and name translations), which
-- matching accepts as it does the user's spellings. A JSON array of strings, replaced by every
-- refresh, as genres are. Existing series get theirs at their next refresh.
ALTER TABLE series ADD COLUMN alt_titles TEXT;
