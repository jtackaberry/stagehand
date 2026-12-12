-- A possible match is a release that failed the title rule only on the title. It's kept so the
-- user can choose it, and is never taken automatically unless pinned.
ALTER TABLE episode_candidates ADD COLUMN possible INTEGER NOT NULL DEFAULT 0;

-- Scores now lead with a bit for a strict match, so a possible match sorts below every strict
-- one. Everything saved before this was strict, so it gets the bit, in the packed score, its
-- JSON breakdown, and the score recorded for an episode's file.
UPDATE episode_candidates SET score = score | (1 << 43),
    score_detail = CASE WHEN json_valid(score_detail)
        THEN json_set(score_detail, '$.strict', json('true')) ELSE score_detail END;
UPDATE episodes SET file_score = file_score | (1 << 43) WHERE file_score IS NOT NULL;
