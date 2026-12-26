-- Library search matches the paths of deduplicated files as well as their tags.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY track_aliases_path_trgm ON track_aliases USING gin (file_path gin_trgm_ops);
