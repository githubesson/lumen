import { useEffect, useRef, useState, type FormEvent } from "react";
import { useNavigate } from "react-router-dom";
import { api, ApiError, errorMessage, type ImportMatch, type ImportRow, type ImportSong, type PlaylistImportStatus } from "../api";
import { Button } from "../components/Button";
import ErrorBanner from "../components/ErrorBanner";
import { Field, TextInput } from "../components/Field";
import PageHeader from "../components/PageHeader";
import Switch from "../components/Switch";
import { usePlaylists } from "../context/Playlists";
import { fmtDurationMs, pluralize } from "../lib/format";

type Preview = NonNullable<PlaylistImportStatus["preview"]>;

function discard(id: string) {
  // Jobs expire on the server even when the network is gone.
  void api.cancelPlaylistImport(id).catch(() => undefined);
}

export default function PlaylistImport() {
  const navigate = useNavigate();
  const { reload } = usePlaylists();
  const [url, setUrl] = useState("");
  const [tidal, setTidal] = useState(false);
  const [job, setJob] = useState<PlaylistImportStatus>();
  const [failures, setFailures] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const generation = useRef(0);
  const active = useRef<string>();

  function reset() {
    generation.current++;
    if (active.current) discard(active.current);
    active.current = undefined;
    setJob(undefined);
    setFailures(0);
    setBusy(false);
    setError("");
  }

  useEffect(() => () => {
    generation.current++;
    if (active.current) discard(active.current);
  }, []);

  async function start(e: FormEvent) {
    e.preventDefault();
    if (busy || !url.trim()) return;
    const run = ++generation.current;
    setBusy(true);
    setError("");
    try {
      const initial = await api.startPlaylistImport(url.trim(), tidal);
      if (run !== generation.current) return discard(initial.id);
      active.current = initial.id;
      setJob(initial);
    } catch (err) {
      if (run === generation.current) {
        setError(errorMessage(err, "Could not start the import."));
        setBusy(false);
      }
    }
  }

  useEffect(() => {
    if (job?.state !== "working") return;
    const controller = new AbortController();
    const { signal } = controller;
    const timer = setTimeout(async () => {
      try {
        const next = await api.playlistImportStatus(job.id, { signal });
        if (signal.aborted || active.current !== job.id) return;
        if (next.state !== "working" && !next.preview) {
          reset();
          setError(next.error || "Could not load this playlist.");
          return;
        }
        setJob(next);
        setFailures(0);
        setError("");
        setBusy(next.state === "working");
      } catch (err) {
        if (signal.aborted || active.current !== job.id) return;
        if (err instanceof ApiError && err.status === 404) {
          active.current = undefined;
          reset();
          setError(errorMessage(err, "Preview expired. Start a new import."));
          return;
        }
        setFailures(failures + 1);
        if (failures === 2) setError("Could not check the import. Retrying automatically.");
      }
    }, failures >= 3 ? 15_000 : 750 * 2 ** failures);
    return () => { clearTimeout(timer); controller.abort(); };
  }, [job, failures]);

  useEffect(() => {
    if (!job?.preview || busy) return;
    const timer = setInterval(async () => {
      try {
        await api.keepPlaylistImportAlive(job.id);
      } catch (err) {
        // Retry transient failures next interval. Leave edits visible on expiry.
        if (err instanceof ApiError && err.status === 404 && active.current === job.id) {
          clearInterval(timer);
          setError(errorMessage(err, "Preview expired. Start a new import."));
        }
      }
    }, 60_000);
    return () => clearInterval(timer);
  }, [job, busy]);

  async function save(name: string, ids: string[], positions: number[]) {
    if (busy || !job || !name.trim() || !ids.length) return;
    const run = generation.current;
    setError("");
    setBusy(true);
    // Saving is idempotent while this preview is alive. Leaving the page
    // should not cancel a save the listener already confirmed.
    active.current = undefined;
    try {
      const created = await api.savePlaylistImport(job.id, name.trim(), ids, positions);
      void reload();
      if (run === generation.current) navigate(`/playlists/${created.id}`, { replace: true });
    } catch (err) {
      if (run !== generation.current) return;
      active.current = job.id;
      setBusy(false);
      setError(errorMessage(err, "Could not save this playlist. Try again."));
    }
  }

  return (
    <div className="view">
      <PageHeader title="Import playlist" count={job?.preview && pluralize(job.preview.rows.length, "track")} />
      {job?.preview ? (
        <Review preview={job.preview} tidal={tidal} busy={busy} error={error} save={save} back={reset} />
      ) : (
        <form className="mt-5 grid max-w-xl gap-4 text-sm" onSubmit={start}>
          <p className="m-0 text-muted-foreground">
            Bring a public playlist from Spotify, Apple Music, TIDAL, Deezer or YouTube into your library.
          </p>
          <Field label="Playlist link" hint="Use the full link to a playlist with up to 1,000 tracks.">
            <TextInput autoFocus type="url" placeholder="https://open.spotify.com/playlist/…"
              value={url} onChange={(e) => setUrl(e.target.value)} required disabled={busy} />
          </Field>
          <div className="flex items-center justify-between gap-4">
            <div>
              <div id="import-tidal" className="font-medium">Search TIDAL for missing tracks</div>
              <div id="import-tidal-info" className="text-xs text-muted-foreground">
                Send unmatched titles and artists to the server’s TIDAL search.
              </div>
            </div>
            <Switch title="Search TIDAL for missing tracks" aria-labelledby="import-tidal" aria-describedby="import-tidal-info"
              checked={tidal} onChange={setTidal} disabled={busy} />
          </div>
          <p className="m-0 text-sm text-muted-foreground">
            Preview sends the link to Lab86, which stores a copy and creates a share link that works for 48 hours.
            Only import playlists you have permission to share.
          </p>
          {error && <ErrorBanner message={error} />}
          <div className="flex flex-wrap items-center gap-2">
            {failures >= 3 ? (
              <Button variant="primary" onClick={() => { setError(""); setFailures(0); }}>Check again</Button>
            ) : busy ? (
              <span role="status">{job?.total ? `Matching tracks… ${job.done} of ${job.total}` : "Reading playlist…"}</span>
            ) : (
              <Button type="submit" variant="primary" disabled={!url.trim()}>Preview playlist</Button>
            )}
            <Button variant="ghost" onClick={busy ? reset : () => navigate(-1)}>Cancel</Button>
          </div>
        </form>
      )}
    </div>
  );
}

function describe(song: ImportSong) {
  return [song.title || "Untitled", song.artist, song.album, song.duration_ms > 0 && fmtDurationMs(song.duration_ms)]
    .filter(Boolean).join(" · ");
}

function source(track: ImportMatch) {
  return track.id.startsWith("tidal:") ? "TIDAL" : "Library";
}

const PAGE_SIZE = 25;

function Review({ preview, tidal, busy, error, save, back }: {
  preview: Preview;
  tidal: boolean;
  busy: boolean;
  error: string;
  save: (name: string, ids: string[], positions: number[]) => void;
  back: () => void;
}) {
  const [name, setName] = useState(preview.name);
  const [matches, setMatches] = useState(() => preview.rows.map((r) => r.match));
  const [included, setIncluded] = useState(() => preview.rows.map((r) => !!r.match && !r.review));
  const [editing, setEditing] = useState<number>();
  const [page, setPage] = useState(0);
  const [skippedOnly, setSkippedOnly] = useState(false);
  const selected = matches.flatMap((m, i) => m && included[i] ? [{ id: m.id, position: i + 1 }] : []);
  const remote = selected.filter(({ id }) => id.startsWith("tidal:")).length;
  const skipped = matches.length - selected.length;
  const indices = preview.rows.flatMap((_, i) => !skippedOnly || !included[i] ? [i] : []);
  const pages = Math.ceil(indices.length / PAGE_SIZE);
  const current = Math.min(page, Math.max(0, pages - 1));
  function include(i: number, value: boolean) {
    setIncluded(included.map((old, n) => n === i ? value : old));
    setEditing(undefined);
  }
  function changePage(next: number) {
    setPage(next);
    setEditing(undefined);
  }

  return (
    <div className="mt-5 grid max-w-3xl gap-4 text-sm">
      <Field label="Name" hint="This creates a private playlist. Skipped tracks won’t be added.">
        <TextInput value={name} onChange={(e) => setName(e.target.value)} disabled={busy} />
      </Field>
      {preview.warning && <p className="m-0 text-muted-foreground" role="status">{preview.warning}</p>}
      <div className="flex flex-wrap items-center gap-2">
        <span className="mr-auto" role="status">{selected.length - remote} in library · {remote} on TIDAL · {skipped} skipped</span>
        <Button size="sm" disabled={busy || (!skipped && !skippedOnly)} onClick={() => {
          setSkippedOnly(!skippedOnly);
          changePage(0);
        }}>{skippedOnly ? "Show all" : "Review skipped"}</Button>
      </div>
      {error && <ErrorBanner message={error} />}
      <div className="flex flex-wrap items-center gap-2">
        <Button variant="primary" disabled={busy || !selected.length || !name.trim()}
          onClick={() => save(name, selected.map((m) => m.id), selected.map((m) => m.position))}>
          {busy ? "Importing…" : `Import ${pluralize(selected.length, "track")}`}
        </Button>
        <Button variant="ghost" disabled={busy} onClick={back}>Back</Button>
      </div>
      {pages > 1 && <div className="flex items-center gap-2">
        <Button size="sm" disabled={busy || !current} onClick={() => changePage(current - 1)}>Previous</Button>
        <span>Page {current + 1} of {pages}</span>
        <Button size="sm" disabled={busy || current + 1 === pages} onClick={() => changePage(current + 1)}>Next</Button>
      </div>}
      {!indices.length && <span role="status">All tracks included.</span>}
      <ol className="m-0 grid min-w-0 list-none p-0">
        {indices.slice(current * PAGE_SIZE, (current + 1) * PAGE_SIZE).map((i) => {
          const row = preview.rows[i];
          const match = matches[i];
          const label = !match ? "No match" : included[i] ? source(match)
            : row.review && row.match === match ? "Check match" : "Skipped";
          return (
            <li key={i} className="grid min-w-0 gap-3 border-t border-border py-3">
              <div className="flex flex-wrap items-center gap-3">
                <div className="min-w-0 flex-1 wrap-anywhere" style={{ flexBasis: 240 }}>
                  <div className="font-medium">{i + 1}. {describe(row)}</div>
                  <div className="text-xs text-muted-foreground">
                    {label}{match && !included[i] && ` · ${source(match)}`}
                    {match && describe(match) !== describe(row) && ` · ${describe(match)}`}
                  </div>
                </div>
                <div className="flex gap-2">
                  {match && <Button size="sm" disabled={busy} onClick={() => include(i, !included[i])}>
                    {included[i] ? "Skip" : "Include"}
                  </Button>}
                  <Button size="sm" disabled={busy} aria-expanded={editing === i}
                    onClick={() => setEditing(editing === i ? undefined : i)}>
                    {editing === i ? "Close" : match ? "Change" : "Find track"}
                  </Button>
                </div>
              </div>
              {editing === i && <FindTrack row={row} tidal={tidal} disabled={busy} choose={(track) => {
                setMatches(matches.map((old, n) => n === i ? track : old));
                include(i, true);
              }} />}
            </li>
          );
        })}
      </ol>
    </div>
  );
}

function FindTrack({ row, tidal, disabled, choose }: {
  row: ImportRow;
  tidal: boolean;
  disabled: boolean;
  choose: (track: ImportMatch) => void;
}) {
  const [query, setQuery] = useState(row.title);
  const [results, setResults] = useState<ImportMatch[]>();
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const request = useRef<AbortController>();
  useEffect(() => () => request.current?.abort(), []);

  async function search(e: FormEvent) {
    e.preventDefault();
    if (busy || disabled || !query.trim()) return;
    const controller = new AbortController();
    request.current = controller;
    setBusy(true);
    setResults(undefined);
    setMessage("");
    try {
      const result = await api.search({ q: query.trim(), limit: 6, type: "track",
        sources: tidal ? ["local", "tidal"] : ["local"], signal: controller.signal });
      setResults(result.tracks.map((t) => ({
        id: t.id, title: t.title, artist: t.artist ?? "", album: t.album_title ?? "", duration_ms: t.duration_ms,
      })));
      setMessage(result.warnings?.join(" ") ?? "");
    } catch (err) {
      setMessage(errorMessage(err, "Could not search for tracks."));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="grid min-w-0 gap-2" onSubmit={search}>
      <div className="flex items-center gap-2">
        <TextInput autoFocus aria-label="Search tracks" value={query} disabled={busy || disabled}
          onChange={(e) => { setQuery(e.target.value); setResults(undefined); setMessage(""); }} />
        <Button type="submit" size="sm" disabled={busy || disabled || !query.trim()}>{busy ? "Searching…" : "Search"}</Button>
      </div>
      {message && <p className="m-0 text-muted-foreground" role="status">{message}</p>}
      {results?.length === 0 && <span role="status">No tracks found.</span>}
      {results?.map((t) => (
        <div key={t.id} className="flex min-w-0 items-center gap-3">
          <span className="min-w-0 flex-1 wrap-anywhere">{source(t)} · {describe(t)}</span>
          <Button size="sm" disabled={disabled} onClick={() => choose(t)}>Use track</Button>
        </div>
      ))}
    </form>
  );
}
