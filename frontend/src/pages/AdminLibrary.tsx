import { useCallback, useMemo, useState } from "react";
import { api, type MusicRoot } from "../api";
import ErrorBanner from "../components/ErrorBanner";
import AdminPanel from "../components/admin/AdminPanel";
import { useApiResource } from "../lib/useApiResource";
import { APITrackerPinsSection } from "./admin/APITrackerPinsSection";
import { ArtistGridPinsSection } from "./admin/ArtistGridPinsSection";
import { FilenPinsSection } from "./admin/FilenPinsSection";
import { MusicRootsSection } from "./admin/MusicRootsSection";
import type { useAdminRescan } from "./admin/useAdminRescan";
import { TidalSection, type useTidalAccounts } from "./admin/TidalSection";

/** Share the folder list, but give each section fresh forms and action errors. */
export function LibraryAdminSection({ section, scan, tidal }: {
  section: "library" | "tidal" | "imports";
  scan: ReturnType<typeof useAdminRescan>;
  tidal: ReturnType<typeof useTidalAccounts>;
}) {
  const {
    data: roots,
    error: loadError,
    reload: reloadRoots,
  } = useApiResource<MusicRoot[]>(
    () => api.listMusicRoots(),
    "Failed to load roots.",
    { cacheKey: "admin:roots" },
  );
  const [actionError, setActionError] = useState<string | null>(null);
  const error = actionError ?? (section === "library" ? scan.error : null) ?? loadError;

  const onError = useCallback((message: string) => {
    setActionError(message || null);
  }, []);

  const rootOptions = useMemo(
    () =>
      (roots ?? []).map((r) => ({
        value: r.path,
        label: r.primary
          ? `Primary - ${r.path}`
          : `${r.label || "Source"} - ${r.path}`,
        disabled: !r.exists,
      })),
    [roots],
  );

  const sources = { rootOptions, defaultRootPath: roots?.[0]?.path ?? "", onError };

  return (
    <AdminPanel>
      {error && <ErrorBanner message={error} />}
      {section === "library" && (
        <MusicRootsSection roots={roots} scan={scan} reloadRoots={reloadRoots} onError={onError} />
      )}
      {section === "tidal" && <TidalSection roots={roots} tidal={tidal} />}
      {section === "imports" && (
        <>
          <APITrackerPinsSection {...sources} />
          <ArtistGridPinsSection {...sources} />
          <FilenPinsSection {...sources} />
        </>
      )}
    </AdminPanel>
  );
}
