import {
  createContext,
  createElement,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
  type RefObject,
} from "react";
import { getTweaks, isElectron, saveTweaks } from "./platform";

const STORAGE_KEY = "player:sinkId";
const DEFAULT_DEVICE_ID = "default";

interface OutputDevice {
  deviceId: string;
  label: string;
}

interface AudioOutputCtx {
  /** True when the platform exposes `setSinkId` (Chromium-based environments incl. Electron). */
  supported: boolean;
  devices: OutputDevice[];
  /** Selected sinkId. Empty string `""` means the system default. */
  deviceId: string;
  /** Last error from `setSinkId` / `enumerateDevices`, surfaced for the UI. */
  error: string | null;
  /** Persist and apply a new sinkId. */
  selectDevice: (id: string) => Promise<void>;
  /** Re-run `enumerateDevices`. Triggers a one-shot mic grant so labels populate. */
  refresh: (requestLabels?: boolean) => Promise<void>;
}

const AudioOutputContext = createContext<AudioOutputCtx | null>(null);

interface ProviderProps {
  audioRefs: readonly RefObject<HTMLAudioElement>[];
  children: ReactNode;
}

type AudioElementWithSink = HTMLAudioElement & {
  setSinkId?: (id: string) => Promise<void>;
  sinkId?: string;
};

function isSupported(): boolean {
  if (typeof window === "undefined") return false;
  if (!window.navigator?.mediaDevices?.enumerateDevices) return false;
  return "setSinkId" in HTMLMediaElement.prototype;
}

/**
 * Unlocks `audiooutput` labels by briefly opening a microphone stream.
 * Without a prior `getUserMedia` grant Chromium returns blank labels for
 * non-default devices. In Electron the main-process permission handler
 * auto-approves, so this resolves silently.
 */
async function unlockLabels(): Promise<void> {
  try {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    stream.getTracks().forEach((t) => t.stop());
  } catch {
    // Permission denied — we can still list devices, just without labels.
  }
}

async function listOutputs(): Promise<{ devices: OutputDevice[]; labelled: boolean }> {
  const all = (await navigator.mediaDevices.enumerateDevices()).filter(
    (d) => d.kind === "audiooutput",
  );
  return {
    labelled: all.every((d) => d.label !== ""),
    devices: all.map((d, i) => ({
      deviceId: d.deviceId,
      label: d.label || (d.deviceId === "default" ? "System default" : `Output ${i + 1}`),
    })),
  };
}

export function AudioOutputProvider({ audioRefs, children }: ProviderProps) {
  const supported = useMemo(() => isSupported(), []);
  const [devices, setDevices] = useState<OutputDevice[]>([]);
  const [deviceId, setDeviceId] = useState<string>(() => {
    if (typeof window === "undefined") return "";
    return localStorage.getItem(STORAGE_KEY) ?? "";
  });
  const [error, setError] = useState<string | null>(null);
  // A new choice or unmount supersedes any pending desktop read or sink
  // failure, including when a device is selected twice.
  const generation = useRef(0);
  const desiredRef = useRef(deviceId);
  const remember = useCallback((id: string, saveDesktop: boolean) => {
    desiredRef.current = id;
    setDeviceId(id);
    try {
      if (id) localStorage.setItem(STORAGE_KEY, id);
      else localStorage.removeItem(STORAGE_KEY);
    } catch {
      // Storage may be disabled.
    }
    if (saveDesktop && isElectron()) {
      void saveTweaks({ audioSinkId: id }).catch(() => {});
    }
  }, []);

  const applySink = useCallback(
    async (id: string) => {
      const request = ++generation.current;
      const elements = audioRefs
        .map((ref) => ref.current as AudioElementWithSink | null)
        .filter((el): el is AudioElementWithSink => !!el?.setSinkId);
      if (!elements.length) return;
      try {
        await Promise.all(elements.map((el) => el.setSinkId!(id)));
        if (request === generation.current) setError(null);
      } catch (e) {
        if (request !== generation.current) return;
        setError((e as Error).message || String(e));
        if ((e as DOMException).name === "NotFoundError" && id !== "") {
          // Use the default for this session. Keep the saved choice for the
          // next launch, when the device may be connected again.
          setDeviceId("");
          await Promise.all(
            elements.map((el) => el.setSinkId!("").catch(() => {})),
          );
        }
      }
    },
    [audioRefs],
  );

  const refresh = useCallback(async (requestLabels = true) => {
    if (!supported) return;
    try {
      const listed = await listOutputs();
      // Only open the microphone while the browser is hiding device names.
      if (requestLabels && !listed.labelled) {
        await unlockLabels();
        setDevices((await listOutputs()).devices);
      } else {
        setDevices(listed.devices);
      }
    } catch (e) {
      setError((e as Error).message);
    }
  }, [supported]);

  const selectDevice = useCallback(
    async (id: string) => {
      remember(id, true);
      await applySink(id);
    },
    [applySink, remember],
  );

  useEffect(() => {
    if (!supported) return;
    let frame: number | null = null;
    const tryApply = () => {
      frame = null;
      if (audioRefs.some((ref) => !ref.current)) {
        frame = requestAnimationFrame(tryApply);
        return;
      }
      const id = desiredRef.current;
      // A fresh element already plays to the default device.
      if (id && id !== DEFAULT_DEVICE_ID) void applySink(id);
    };
    // Read desktop settings before applying origin storage. An explicit
    // empty id means system default. Only an absent id needs migration.
    const request = generation.current;
    const restore = async () => {
      if (isElectron()) {
        const settings = await getTweaks().catch(() => null);
        if (request !== generation.current) return;
        if (typeof settings?.audioSinkId === "string") {
          remember(settings.audioSinkId, false);
        } else if (settings && desiredRef.current) {
          remember(desiredRef.current, true);
        }
      }
      tryApply();
    };
    void restore();
    return () => {
      generation.current += 1;
      if (frame !== null) cancelAnimationFrame(frame);
    };
  }, [supported, applySink, audioRefs, remember]);

  const value = useMemo<AudioOutputCtx>(
    () => ({ supported, devices, deviceId, error, selectDevice, refresh }),
    [supported, devices, deviceId, error, selectDevice, refresh],
  );

  // `value` closes over callbacks that read `audioRefs[n].current`, but only
  // from event handlers — no ref is dereferenced during this render.
  // eslint-disable-next-line react-hooks/refs
  return createElement(AudioOutputContext.Provider, { value }, children);
}

export function useAudioOutput(): AudioOutputCtx {
  const ctx = useContext(AudioOutputContext);
  if (!ctx) throw new Error("useAudioOutput requires AudioOutputProvider");
  return ctx;
}

/**
 * Enumerates output devices while `active` (the Settings output row mounts it,
 * so only showing that row can ask for the microphone). Hardware changes
 * re-list without reopening the mic.
 */
export function useAudioOutputDevices(active = true): AudioOutputCtx {
  const output = useAudioOutput();
  const { supported, refresh } = output;
  useEffect(() => {
    if (!active || !supported) return;
    void refresh();
    const onChange = () => { void refresh(false); };
    navigator.mediaDevices.addEventListener("devicechange", onChange);
    return () => navigator.mediaDevices.removeEventListener("devicechange", onChange);
  }, [active, supported, refresh]);
  return output;
}
