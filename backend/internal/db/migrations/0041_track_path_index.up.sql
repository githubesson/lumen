-- Deletes, prunes and the watcher find tracks by file (=) and by folder (^@).
-- SP-GiST serves both, and takes paths of any length: a B-tree rejects those
-- over about 2,700 bytes, and a path can have 4,095.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY tracks_file_path_idx ON tracks USING spgist (file_path);
