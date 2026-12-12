import { useEffect, useState } from "react";
import { api, errorMessage, type AnalysisAction, type AnalysisStatus } from "../../api";
import { Button } from "../../components/Button";
import ErrorBanner from "../../components/ErrorBanner";
import { libraryChanged } from "../../lib/events";
import { useApiResource } from "../../lib/useApiResource";
import { AdminSectionTitle } from "./AdminSectionTitle";

function duration(seconds: number) {
  if (seconds < 60) return "under a minute";
  const minutes = Math.ceil(seconds / 60);
  if (minutes < 60) return `about ${minutes} min`;
  const hours = Math.floor(minutes / 60);
  return minutes % 60 ? `about ${hours} hr ${minutes % 60} min` : `about ${hours} hr`;
}

function tracks(count: number) {
  return count === 1 ? "1 track" : `${count.toLocaleString()} tracks`;
}

function summary(status: AnalysisStatus, pending: number) {
  if (!status.ffmpeg) return "Install FFmpeg on the server and restart Lumen to analyze audio.";
  if (status.mode === "sample") {
    if (!pending) return "Finishing the sample…";
    return `Testing up to ${tracks(Math.min(status.sample_left, pending))}. Lumen will stop after the test.`;
  }
  if (status.mode === "running") {
    if (!pending) return "Watching for new and changed tracks.";
    const limit = status.concurrency ?? 1;
    const label = limit > 1 ? `Analyzing up to ${limit} tracks at a time` : "Analyzing one track at a time";
    return status.estimate_seconds ? `${label} · ${duration(status.estimate_seconds)} left` : `${label}…`;
  }
  if (!status.total) return "Add local music to test analysis.";
  const state = status.mode === "paused" ? "Paused" : "Off";
  if (!pending) return `${state} · Enable analysis to include new music.`;
  if (status.estimate_seconds) {
    return `${state} · The remaining ${tracks(pending)} should take ${duration(status.estimate_seconds)}.`;
  }
  return `${state} · Test up to ${tracks(Math.min(status.sample_limit, pending))} to estimate the time for this library.`;
}

export function AnalysisSection() {
  const { data: status, error, reload, loading } = useApiResource(
    (signal) => api.analysisStatus({ signal }),
    "Couldn’t load audio analysis.",
  );
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<string | null>(null);
  const active = status?.mode === "running" || status?.mode === "sample";
  const pending = status ? status.total - status.completed - status.failed : 0;

  useEffect(() => libraryChanged.on(() => void reload()), [reload]);

  // Never abort a slow read to launch the next poll. When caught up, check
  // at the worker's own idle interval for additions.
  useEffect(() => {
    if (!active || busy || loading || !status?.ffmpeg) return;
    const timer = window.setTimeout(() => void reload(), pending || status.mode === "sample" ? 2000 : 60000);
    return () => window.clearTimeout(timer);
  }, [active, busy, loading, status, pending, reload]);

  const alert = failure ?? error;
  async function control(action: AnalysisAction) {
    setBusy(true);
    setFailure(null);
    try {
      await api.controlAnalysis(action);
    } catch (err) {
      setFailure(errorMessage(err, "Couldn’t update audio analysis."));
    } finally {
      await reload();
      setBusy(false);
    }
  }

  return (
    <section className="surface admin-scan" aria-labelledby="analysis-heading">
      <div className="admin-tools">
        <AdminSectionTitle id="analysis-heading">Audio analysis</AdminSectionTitle>
        <div className="admin-tools">
          {error && <Button size="sm" onClick={() => void reload()}>Refresh</Button>}
          {status && status.failed > 0 && status.ffmpeg && (
            <Button size="sm" disabled={busy} onClick={() => void control("retry")}>
              Requeue failed
            </Button>
          )}
          {active ? (
            <Button size="sm" disabled={busy} onClick={() => void control("pause")}>
              {status.mode === "sample" ? "Stop test" : "Pause analysis"}
            </Button>
          ) : status?.ffmpeg && (
            <>
              {pending > 0 && (
                <Button size="sm" disabled={busy} onClick={() => void control("sample")}>
                  Test sample
                </Button>
              )}
              <Button size="sm" disabled={busy} onClick={() => void control("enable")}>
                {status.mode === "paused" ? "Resume analysis" : "Enable analysis"}
              </Button>
            </>
          )}
        </div>
      </div>
      <p className="admin-hint">
        Lumen uses short excerpts to estimate tempo, energy and brightness for recommendations.
        Enabling analysis includes existing and future tracks. Your files stay unchanged.
      </p>
      {alert && <ErrorBanner message={alert} />}
      {status && (
        <>
          <div className="admin-stats">
            <div className="admin-stat"><span>Analyzed</span><strong>{status.completed.toLocaleString()}</strong></div>
            <div className="admin-stat"><span>Remaining</span><strong>{pending.toLocaleString()}</strong></div>
            <div className="admin-stat"><span>Failed</span><strong>{status.failed.toLocaleString()}</strong></div>
          </div>
          <p className="admin-hint" role="status">{summary(status, pending)}</p>
        </>
      )}
    </section>
  );
}
