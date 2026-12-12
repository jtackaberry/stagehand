-- The episode orderings the series' preferred provider publishes it in, so its page can offer
-- them without asking the provider. A JSON array of orderings, replaced by a refresh that
-- brings them and kept by one that doesn't. NULL means not known, which is how a series reads
-- until its next refresh.
ALTER TABLE series ADD COLUMN orderings TEXT;
