import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import { ResumeCard } from "../components/library/resume-card";

const mock = vi.hoisted(() => ({
  local: null as string | null,
  press: vi.fn(),
  play: vi.fn(),
}));

vi.mock("react-native", () => ({
  View: "div",
  Text: ({ children }: { children: ReactNode }) => <span>{children}</span>,
  Pressable: (props: {
    children: ReactNode;
    onPress: () => void;
    disabled: boolean;
    accessibilityLabel: string;
  }) => {
    mock.press.mockImplementation(props.onPress);
    return (
      <button disabled={props.disabled} aria-label={props.accessibilityLabel}>
        {props.children}
      </button>
    );
  },
  PixelRatio: { get: () => 3 },
  StyleSheet: { create: (styles: unknown) => styles, absoluteFill: {} },
  useWindowDimensions: () => ({ width: 390 }),
}));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn() }));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("expo-image", () => ({
  Image: ({ source, blurRadius }: { source: { uri?: string }; blurRadius?: number }) =>
    source.uri ? <img src={source.uri} alt={blurRadius ? "blurred" : "sleeve"} /> : null,
}));
vi.mock("../lib/offline-mode", () => ({ useTrackUnavailableOffline: () => false }));
vi.mock("../lib/downloads", () => ({
  downloadStore: { subscribe: () => () => {}, coverUriFor: () => mock.local },
}));
vi.mock("../theme/theme", () => ({
  useTheme: () => ({
    color: { bgElev2: "black" },
    radius: { sm: 6, lg: 16 },
    space: { xs: 4, md: 12, lg: 16, xl: 24 },
  }),
}));

const track = { id: "latest", title: "Intro", artist: "Lights", duration_ms: 1000 };

beforeEach(() => {
  mock.local = null;
  mock.play.mockClear();
});

it("resumes the latest track and requests one cover size for both layers", () => {
  const html = renderToStaticMarkup(<ResumeCard track={track} onPress={mock.play} />);
  expect(html).toContain('aria-label="Resume Intro by Lights"');
  expect(html).toContain('alt="blurred"');
  expect(html).toContain('alt="sleeve"');
  const covers = html.match(/src="[^"]*\/api\/tracks\/latest\/cover\?size=\d+/g);
  expect(covers).toHaveLength(2);
  expect(covers?.[0]).toBe(covers?.[1]);
  mock.press();
  expect(mock.play).toHaveBeenCalledWith(track);
});

it("uses the download for both layers when offline", () => {
  mock.local = "file:///cover.jpg";
  const html = renderToStaticMarkup(<ResumeCard track={track} onPress={mock.play} />);
  expect(html.match(/src="file:\/\/\/cover\.jpg"/g)).toHaveLength(2);
  expect(html).not.toContain("/api/");
});

it("disables playback for a removed TIDAL track", () => {
  const html = renderToStaticMarkup(
    <ResumeCard track={{ ...track, unavailable: true }} onPress={mock.play} />,
  );
  expect(html).toContain("Removed from TIDAL");
  expect(html).toContain("disabled");
});
