import { useEffect } from "react";
import { render } from "@testing-library/react";
import { vi } from "vitest";
import { useHtmlAudioAdapter } from "../src/adapters/html-audio-adapter";

export function silenceAudio(native: boolean) {
  vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
  vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue(native ? "probably" : "");
}

export function renderAudioPlayer(nativeHls: boolean) {
  silenceAudio(nativeHls);
  let player!: ReturnType<typeof useHtmlAudioAdapter>;
  function Player() {
    const value = useHtmlAudioAdapter();
    useEffect(() => { player = value; });
    return <><audio ref={value.audioRefs[0]} /><audio ref={value.audioRefs[1]} /></>;
  }
  const { container } = render(<Player />);
  const [active, prepared] = container.querySelectorAll("audio");
  return { adapter: player.adapter, active, prepared };
}
