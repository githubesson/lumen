import { useState } from "react";
import { Server as ServerIcon } from "lucide-react";
import { api, type APITrackerDownload, type APITrackerPin } from "../../api";
import { Field, TextInput } from "../../components/Field";
import { AdminSectionIntro } from "./AdminSectionTitle";
import { DownloadHistoryTable, PinTable } from "./PinComponents";
import { usePinManager } from "./usePinManager";
import {
  PinCreateForm,
  usePinForm,
  type RootOption,
  TrackerFields,
} from "./PinCreateForm";

const pinName = (pin: APITrackerPin) => pin.label || pin.tracker_name || `Tracker ${pin.tracker_id}`;

export function APITrackerPinsSection({
  rootOptions,
  defaultRootPath,
  onError,
}: {
  rootOptions: RootOption[];
  defaultRootPath: string;
  onError: (message: string) => void;
}) {
  const manager = usePinManager<APITrackerPin, APITrackerDownload>({
    list: api.listAPITrackerPins,
    update: api.updateAPITrackerPin,
    remove: api.deleteAPITrackerPin,
    scan: api.scanAPITrackerPin,
    listDownloads: api.listAPITrackerDownloads,
    kind: "API tracker",
    subject: (pin) => ({
      art: { icon: ServerIcon },
      name: pinName(pin),
      detail: `Downloads to ${pin.destination_path}`,
    }),
    onError,
  });

  const [tracker, setTracker] = useState("");
  const [tab, setTab] = useState("");
  const [primaryArtist, setPrimaryArtist] = useState("");
  const [apiBaseURL, setApiBaseURL] = useState("");
  const form = usePinForm({
    defaultRootPath,
    create: (common) =>
      api.createAPITrackerPin({
        ...common,
        tracker: tracker.trim(),
        tab: tab.trim(),
        primary_artist: primaryArtist.trim(),
        api_base_url: apiBaseURL.trim(),
      }),
    reset: () => {
      setTracker("");
      setTab("");
      setPrimaryArtist("");
      setApiBaseURL("");
    },
    reload: manager.reload,
    onError,
    failureMessage: "Failed to pin API tracker.",
  });

  return (
    <section
      aria-labelledby="api-tracker-pins"
      style={{ display: "grid", gap: 14 }}
    >
      <AdminSectionIntro
        id="api-tracker-pins"
        title="API trackers"
        description="Download audio from a Tracker API catalog on a schedule."
        action="Add API tracker"
        form={form}
      />

      <PinCreateForm
        form={form}
        rootOptions={rootOptions}
        submitLabel="Pin tracker"
        hasSource={!!tracker.trim()}
        beforeDestination={
          <Field label="API base URL">
            <TextInput
              value={apiBaseURL}
              onChange={(e) => setApiBaseURL(e.target.value)}
              placeholder="Optional"
            />
          </Field>
        }
        sourceField={
          <Field label="Tracker URL or ID">
            <TextInput
              value={tracker}
              onChange={(e) => setTracker(e.target.value)}
              placeholder="Tracker API /v1/trackers/:id link or raw id"
              required
            />
          </Field>
        }
      >
        <TrackerFields
          tab={tab}
          setTab={setTab}
          primaryArtist={primaryArtist}
          setPrimaryArtist={setPrimaryArtist}
          tabPlaceholder="Optional sheet name"
        />
      </PinCreateForm>

      <PinTable
        manager={manager}
        nameHeader="Tracker"
        emptyLabel="No API tracker pins yet."
        rowKey={(pin) =>
          (pin.id?.trim() ?? "") ||
          `${pin.api_base_url}:${pin.tracker_id}:${pin.destination_path}`
        }
        rowName={pinName}
        renderName={(pin) => (
          <>
            <div className="track-title">
              {pinName(pin)}
            </div>
            <div
              className="track-sub mono"
              style={{ wordBreak: "break-all" }}
            >
              {pin.api_base_url}/v1/trackers/{pin.tracker_id}
            </div>
            {pin.tab && <div className="track-sub">Tab: {pin.tab}</div>}
            {pin.primary_artist && (
              <div className="track-sub">{pin.primary_artist}</div>
            )}
          </>
        )}
      />

      <DownloadHistoryTable
        manager={manager}
        title={(pin) => pin ? pinName(pin) : "API tracker"}
        sourceField="source_url"
      />
    </section>
  );
}
