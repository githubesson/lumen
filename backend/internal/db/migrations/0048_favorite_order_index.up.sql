-- Read favorites in page order, including ties and legacy rows without a timestamp.
-- A concurrent build must be the only statement in this migration.
CREATE INDEX CONCURRENTLY user_track_stats_favorite_order_idx
    ON user_track_stats(user_id, favorited_at DESC NULLS LAST, track_id)
    WHERE favorited;
