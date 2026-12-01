-- The per-series language override becomes an ordered audio preference, a JSON array of
-- language codes and "original". An existing language meant "the language I speak", not "dubs
-- only", so it becomes that language with the original as the fallback.
ALTER TABLE series RENAME COLUMN language TO audio;
UPDATE series SET audio = json_array(audio, 'original') WHERE audio IS NOT NULL AND audio != '';
UPDATE series SET audio = NULL WHERE audio = '';

-- The language the series was made in, as an ISO 639-2/T code, from the providers. NULL
-- until a refresh learns it.
ALTER TABLE series ADD COLUMN original_language TEXT;
