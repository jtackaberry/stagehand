-- A digest of each cached image's bytes, so a page can put it in the image's URL. The URL then
-- changes exactly when the image does, and browsers may keep an image for as long as they
-- like. stagehand_image_hash is a function the store registers with the driver, since SQLite
-- has no hash of its own, and it's the same digest the store computes for images it saves.
ALTER TABLE series_images ADD COLUMN hash TEXT NOT NULL DEFAULT '';
UPDATE series_images SET hash = stagehand_image_hash(data);
