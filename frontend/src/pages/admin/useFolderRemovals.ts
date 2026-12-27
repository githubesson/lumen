import { rootRemovalChangedLibrary } from "@music-library/core/admin/music-roots";
import { useEffect, useState } from "react";
import { api, errorMessage, watchSession, type MusicRoot } from "../../api";
import { libraryChanged } from "../../lib/events";
import { dropCache } from "../../lib/resourceCache";

type Result = { error: string } | { removed: string };
type Job = { sessionEnded: () => boolean; result: Promise<Result> };

// Verification can outlive the page. Keep each result until the Folders
// tab sees it, even when the user leaves and comes back during the request.
const jobs = new Map<string, Job>();

function currentJobs() {
  return new Map([...jobs].filter(([, job]) => !job.sessionEnded()));
}

async function remove(root: MusicRoot, purge: boolean, sessionEnded: () => boolean): Promise<Result> {
  try {
    const result = await api.deleteMusicRoot(root.id, { purge });
    if (!sessionEnded()) {
      dropCache("admin:roots");
      if (rootRemovalChangedLibrary({ purged: purge, deletedTracks: result?.deleted_tracks })) {
        libraryChanged.emit();
      }
    }
    return { removed: root.path };
  } catch (err) {
    return { error: `${root.path}: ${errorMessage(err, "Couldn't remove the folder.")}` };
  }
}

export function useFolderRemovals(onRemoved: (id: string) => void) {
  const [pending, setPending] = useState(currentJobs);
  const [notices, setNotices] = useState(new Map<string, Result>());

  function start(root: MusicRoot, purge: boolean) {
    const previous = jobs.get(root.id);
    if (previous && !previous.sessionEnded()) return;
    const sessionEnded = watchSession();
    jobs.set(root.id, { sessionEnded, result: remove(root, purge, sessionEnded) });
    setPending(currentJobs());
    setNotices((prev) => new Map([...prev].filter(([id, result]) => id !== root.id && "error" in result)));
  }

  useEffect(() => {
    for (const [id, job] of jobs) {
      if (job.sessionEnded()) jobs.delete(id);
    }
    let active = true;
    for (const [id, job] of pending) {
      void job.result.then((result) => {
        if (!active || job.sessionEnded() || jobs.get(id) !== job) return;
        jobs.delete(id);
        if ("removed" in result) onRemoved(id);
        setPending(currentJobs());
        setNotices((prev) => new Map(prev).set(id, result));
      });
    }
    return () => { active = false; };
  }, [pending, onRemoved]);

  return { pending, start, notices };
}
