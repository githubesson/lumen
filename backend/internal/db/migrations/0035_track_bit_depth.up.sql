-- NULL marks existing files awaiting a probe. Zero means no depth was reported.
ALTER TABLE tracks ADD COLUMN bit_depth SMALLINT CHECK (bit_depth >= 0);
