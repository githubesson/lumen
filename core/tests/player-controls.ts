import { vi } from "vitest";
import type { PlayerControls } from "../src/player/player-core";

export function createPlayerControls(): PlayerControls {
  return {
    play: vi.fn(),
    playNext: vi.fn(() => true),
    resume: vi.fn(),
    pause: vi.fn(),
    toggle: vi.fn(),
    next: vi.fn(),
    prev: vi.fn(),
    jumpTo: vi.fn(),
    seek: vi.fn(),
    setVolume: vi.fn(),
    setMuted: vi.fn(),
    toggleMute: vi.fn(),
    setShuffle: vi.fn(),
    toggleShuffle: vi.fn(),
    setRepeat: vi.fn(),
    cycleRepeat: vi.fn(),
  };
}
