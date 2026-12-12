-- Keep only the latest UTC day per listener. Each inner array holds a mix's
-- ordered track UUIDs. No personal metadata or access grants are cached.
CREATE TABLE daily_mixes (
    user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    mix_day DATE NOT NULL,
    picks JSONB NOT NULL CHECK (jsonb_array_length(picks) BETWEEN 1 AND 3)
);
