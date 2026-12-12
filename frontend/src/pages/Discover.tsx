import { useCallback } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { Play, Radio, Radar } from "lucide-react";
import { mixArtwork, radioOptions, useReleaseCheck } from "@music-library/core/player/discovery";
import { startListPlayback } from "@music-library/core/player/play-list";
import { useUtcDay } from "@music-library/core/replay/use-local-day";
import { api, trackArtUrl, type DiscoveryMix, type TrackListItem } from "../api";
import { Button } from "../components/Button";
import CoverArt from "../components/CoverArt";
import EmptyState from "../components/EmptyState";
import ErrorBanner from "../components/ErrorBanner";
import ListPageHeader from "../components/ListPageHeader";
import LoadingState from "../components/LoadingState";
import MediaCard from "../components/MediaCard";
import PageHeader from "../components/PageHeader";
import Section from "../components/Section";
import TrackList from "../components/TrackList";
import { usePlayerControls } from "../context/Player";
import { fmtTotalMs, pluralize } from "../lib/format";
import { useApiResource, type ApiResource } from "../lib/useApiResource";

export default function Discover() {
  const [params] = useSearchParams();
  const day = useUtcDay();
  const seed = params.get("seed");
  return (
    <div className="view discover">
      {seed ? <Station key={seed} seed={seed} /> : <MadeForYou key={day} day={day} id={params.get("mix")} />}
    </div>
  );
}

function Feedback({ error, loading, reload }: Pick<ApiResource<unknown>, "error" | "loading" | "reload">) {
  if (!error) return <LoadingState />;
  return (
    <ErrorBanner>
      {error} <Button size="sm" onClick={() => void reload()} disabled={loading}>Try again</Button>
    </ErrorBanner>
  );
}

function Station({ seed }: { seed: string }) {
  const result = useApiResource((signal) => api.getSongRadio(seed, 0, { signal }), "Could not load song radio.");
  return result.data ? <MixDetail mix={result.data} seed={seed} /> : <Feedback {...result} />;
}

function MadeForYou({ id, day }: { id: string | null; day: string }) {
  const { play } = usePlayerControls();
  const result = useApiResource((signal) => api.getDiscovery({ signal }), "Could not load your mixes.", {
    cacheKey: `discovery:${day}`,
  });
  if (!result.data) return <Feedback {...result} />;
  const { mixes, release_radar: radar } = result.data;
  const all = [...mixes, radar];
  const selected = all.find((mix) => mix.id === id);
  return (
    <>
      {result.error && <Feedback {...result} />}
      {selected ? <MixDetail key={selected.id} mix={selected} /> : (
        <>
          <PageHeader title="Discover" />
          <Section title="Made for you">
            <div className="grid-cards">
              {all.map((mix) => (
                <div key={mix.id} className="card card-linked">
                  <Artwork mix={mix} />
                  <div>
                    <Link className="card-title card-link" to={`?mix=${encodeURIComponent(mix.id)}`}>{mix.title}</Link>
                    <div className="card-sub" title={mix.subtitle}>{mix.subtitle}</div>
                  </div>
                  {mix.tracks.length > 0 && (
                    <button
                      type="button"
                      className="card-play"
                      aria-label={`Play ${mix.title}`}
                      onClick={() => startListPlayback(play, mix.tracks, false)}
                    >
                      <Play className="size-4" />
                    </button>
                  )}
                </div>
              ))}
            </div>
          </Section>
          <RadioPicks />
        </>
      )}
    </>
  );
}

function RadioPicks() {
  const recent = useApiResource((signal) => api.listRecent(6, { signal }), "Could not load recent songs.");
  const tracks = recent.data?.filter((t) => !t.unavailable);
  return (
    <Section title="Song radio" sub="From your recent plays">
      {recent.error ? <Feedback {...recent} /> : !tracks ? <LoadingState /> : tracks.length ? (
        <div className="grid-cards">
          {tracks.map((track) => (
            <MediaCard
              key={track.id}
              to={`?seed=${encodeURIComponent(track.id)}`}
              title={track.title}
              subtitle={track.artist}
              coverUrl={trackArtUrl(track, 256)}
            />
          ))}
        </div>
      ) : <EmptyState title="Pick a song to start a station" hint="Open any song’s menu and choose Go to song radio." />}
    </Section>
  );
}

function Artwork({ mix, large = false }: { mix: DiscoveryMix; large?: boolean }) {
  const tracks = mixArtwork(mix.tracks);
  return (
    <div className={`mix-art ${large ? "detail-art" : "card-art"}`} data-grid={tracks.length === 4} aria-hidden="true">
      {tracks.length ? tracks.map((track) => (
        <CoverArt key={track.id} label={track.title} src={trackArtUrl(track, tracks.length === 4 ? 160 : 320)} />
      )) : <Radar className="size-12" />}
    </div>
  );
}

function MixDetail({ mix: base, seed }: { mix: DiscoveryMix; seed?: string }) {
  const { play } = usePlayerControls();
  const { mix, info, warning, check, pending, radar } = useReleaseCheck(base);
  const { tracks } = mix;
  const start = useCallback((track: TrackListItem) => {
    play(track, tracks, seed ? radioOptions(seed, mix) : undefined);
  }, [play, tracks, seed, mix]);
  const first = tracks.find((track) => !track.unavailable);
  return (
    <>
      <ListPageHeader
        kind={seed ? "Song radio" : "Made for you"}
        title={mix.title}
        description={mix.subtitle}
        art={seed && first
          ? <CoverArt className="detail-art" label={first.title} src={trackArtUrl(first, 400)} />
          : <Artwork mix={mix} large />}
        meta={first && (
          <>
            <span>{pluralize(tracks.length, "track")}</span>
            <span className="dot" />
            <span>{fmtTotalMs(tracks.reduce((ms, t) => ms + t.duration_ms, 0))}</span>
          </>
        )}
        actions={
          <>
            {first && (
              <Button
                variant="primary"
                leadingIcon={seed ? <Radio className="size-4" /> : <Play className="size-4" />}
                onClick={() => start(first)}
              >
                {seed ? "Start radio" : "Play mix"}
              </Button>
            )}
            {radar && (
              <Button onClick={() => void check()} disabled={pending} title="Search TIDAL for new releases by your top artists">
                Check TIDAL
              </Button>
            )}
          </>
        }
      />
      {info && <p role="status" className="text-sm text-muted-foreground">{info}</p>}
      {warning && <ErrorBanner message={warning} />}
      <TrackList
        tracks={tracks}
        onPlayTrack={seed ? start : undefined}
        emptyState={<EmptyState title={seed ? "No related tracks yet" : "No new releases yet"} hint="Play or favorite more music to shape your recommendations." />}
      />
    </>
  );
}
