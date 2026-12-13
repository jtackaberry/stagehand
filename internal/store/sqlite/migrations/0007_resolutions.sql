-- A series' single quality becomes two ordered lists of what it accepts, each a JSON array of
-- names, most preferred first, never empty.
--
--   resolutions    drawn from "UHD", "HD", "SD"
--   dynamic_range  drawn from "DV", "HDR10+", "HDR", "SDR"
--
-- A quality maps to the resolution it named, and Any to all three. Nothing filtered on dynamic
-- range before, so every series starts by accepting all of it.
ALTER TABLE series ADD COLUMN resolutions TEXT NOT NULL DEFAULT '["HD"]';
ALTER TABLE series ADD COLUMN dynamic_range TEXT NOT NULL DEFAULT '["DV","HDR10+","HDR","SDR"]';

UPDATE series SET resolutions = CASE quality
    WHEN 'UHD' THEN '["UHD"]'
    WHEN 'SD'  THEN '["SD"]'
    WHEN 'Any' THEN '["UHD","HD","SD"]'
    ELSE '["HD"]'
END;

ALTER TABLE series DROP COLUMN quality;
