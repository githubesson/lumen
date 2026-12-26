import { asyncifySyncStorage } from "@music-library/core/storage";

const KEY = "mlib-tab-device-id";

function take(): string | null {
  try {
    const id = sessionStorage.getItem(KEY);
    sessionStorage.removeItem(KEY);
    return id;
  } catch {
    return null;
  }
}

// Duplicating a tab copies its sessionStorage, so the ID is only in there while
// no page uses it: taken out on load and put back when the page goes away.
let deviceId = take();
window.addEventListener("pagehide", () => {
  try {
    if (deviceId) sessionStorage.setItem(KEY, deviceId);
  } catch {
    // Storage is blocked: a reload becomes a new device.
  }
});
window.addEventListener("pageshow", (event) => {
  if (event.persisted) take();
});

/**
 * Holds a browser tab's playback device ID, across reloads but never shared
 * with another tab. Each tab has its own player, and the server allows one
 * connection per device: tabs with the same ID would keep disconnecting each
 * other.
 */
export const tabDeviceStorage = asyncifySyncStorage({
  getItem: () => deviceId,
  setItem: (_key, value) => {
    deviceId = value;
  },
  removeItem: () => {
    deviceId = null;
  },
});
