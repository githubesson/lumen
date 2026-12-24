-- Deleting an account checks each uploaded file for an alias before removing it.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY track_aliases_file_path_idx ON track_aliases(file_path);
