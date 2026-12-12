-- Keep only the most recent stations per listener. Track UUIDs record order,
-- not permission to play. Each continuation checks current visibility.
CREATE TABLE radio_stations (
    station_id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    seed TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    track_ids UUID[] NOT NULL CHECK (cardinality(track_ids) > 0)
);

CREATE INDEX radio_stations_by_listener ON radio_stations (user_id, created_at DESC, station_id DESC);
