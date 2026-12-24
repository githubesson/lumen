-- Every ingested file clears its errors by path, and a broken file adds a row
-- on each scan.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY ingest_errors_file_path_idx ON ingest_errors(file_path);
