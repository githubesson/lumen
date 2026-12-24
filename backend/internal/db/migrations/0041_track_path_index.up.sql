-- Deletes, prunes and the watcher find tracks by file, and by folder with
-- starts_with, which needs text_pattern_ops unless the database sorts in C.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY tracks_file_path_idx ON tracks(file_path text_pattern_ops);
