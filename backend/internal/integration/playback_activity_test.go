package integration

import (
	"testing"
	"time"

	"github.com/githubesson/lumen/internal/activity"
)

func TestStalePlaybackActivityIsDeleted(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	userID := redteamUser(t, ctx, pool)
	store := activity.NewStore(pool)
	for _, device := range []string{"closed-tab", "last-night", "open-tab"} {
		if _, err := store.Upsert(ctx, activity.UpsertInput{UserID: userID, DeviceID: device, TrackID: "track", Title: "Song"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_activity SET updated_at = NOW() - CASE device_id WHEN 'closed-tab' THEN INTERVAL '25 hours' ELSE INTERVAL '9 hours' END
		WHERE user_id = $1 AND device_id <> 'open-tab'`, userID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteStale(ctx); err != nil {
		t.Fatal(err)
	}
	left, err := store.ListRecent(ctx, userID, 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0].DeviceID != "open-tab" || left[1].DeviceID != "last-night" {
		t.Fatalf("devices left = %+v, want open-tab and last-night", left)
	}
}

// Exercise PostgreSQL parameter inference, which an in-memory store cannot test.
func TestPlaybackActivityVolumeRoundTrip(t *testing.T) {
	ctx, pool := openRedteamDB(t)
	store := activity.NewStore(pool)
	type desktop struct {
		volume float64
		muted  bool
	}
	for _, test := range []struct {
		name       string
		before     *desktop
		device     string
		volume     *float64
		muted      *bool
		wantVolume float64
		wantMuted  bool
	}{
		{"default volume", nil, "desktop", nil, nil, 1, false},
		{"fractional update", &desktop{1, false}, "desktop", new(0.8), new(false), 0.8, false},
		{"lower volume while muted", &desktop{0.8, false}, "desktop", new(0.25), new(true), 0.25, true},
		{"omitted values preserve state", &desktop{0.25, true}, "desktop", nil, nil, 0.25, true},
		{"explicit zero and unmute", &desktop{0.25, true}, "desktop", new(0.0), new(false), 0, false},
		{"omitted volume preserves zero", &desktop{0, false}, "desktop", nil, nil, 0, false},
		{"full volume", &desktop{0, false}, "desktop", new(1.0), nil, 1, false},
		{"quiet fractional volume", &desktop{1, false}, "desktop", new(0.01), nil, 0.01, false},
		{"clamp below zero", &desktop{0.01, false}, "desktop", new(-0.5), nil, 0, false},
		{"clamp above one", &desktop{0, false}, "desktop", new(1.5), nil, 1, false},
		{"fractional insert", &desktop{1, false}, "phone", new(0.65), new(true), 0.65, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			userID := redteamUser(t, ctx, pool)
			upsert := func(device string, volume *float64, muted *bool) *activity.Activity {
				t.Helper()
				row, err := store.Upsert(ctx, activity.UpsertInput{
					UserID: userID, DeviceID: device, DeviceName: device,
					TrackID: "track", Title: "Song", IsPlaying: true,
					Volume: volume, Muted: muted,
				})
				if err != nil {
					t.Fatal(err)
				}
				return row
			}
			if before := test.before; before != nil {
				upsert("desktop", &before.volume, &before.muted)
			}
			check := func(source string, row *activity.Activity) {
				t.Helper()
				if row == nil || row.Volume != test.wantVolume || row.Muted != test.wantMuted {
					t.Errorf("%s = %+v; want volume %g, muted %t", source, row, test.wantVolume, test.wantMuted)
				}
			}
			check("upsert", upsert(test.device, test.volume, test.muted))
			current, err := store.Current(ctx, userID, "", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			check("current activity", current)
			recent, err := store.ListRecent(ctx, userID, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for i := range recent {
				if recent[i].DeviceID == test.device {
					check("device snapshot", &recent[i])
					found = true
				}
			}
			if !found {
				t.Fatal("device missing from recent activity")
			}
		})
	}
}
