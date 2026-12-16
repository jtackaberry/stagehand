-- Why the series doesn't accept a candidate (its resolution or dynamic range), NULL when it
-- does. A refused candidate is only downloaded once the user pins it, as a possible match is,
-- where a disqualified one can never be. Existing candidates start unrefused, and the re-rank
-- that follows a change of score layout fills it in.
ALTER TABLE episode_candidates ADD COLUMN refused TEXT;
