import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import { ResumeCard } from "../components/library/resume-card";

const mock = vi.hoisted(() => ({
  local: null as string | null,
  unavailableOffline: false,
  pressed: false,
  width: 390,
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
    accessibilityHint?: string;
    accessibilityState: { disabled: boolean };
    style: (state: { pressed: boolean }) => { opacity: number };
  }) => {
    mock.press.mockImplementation(props.onPress);
    return (
      <button
        disabled={props.disabled}
        aria-label={props.accessibilityLabel}
        aria-disabled={props.accessibilityState.disabled}
        title={props.accessibilityHint}
        style={{ opacity: props.style({ pressed: mock.pressed }).opacity }}
      >
        {props.children}
      </button>
    );
  },
  PixelRatio: { get: () => 3 },
  StyleSheet: { create: (styles: unknown) => styles, absoluteFill: {} },
  useWindowDimensions: () => ({ width: mock.width }),
}));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn() }));
vi.mock("expo-symbols", () => ({
  SymbolView: ({ name }: { name: { ios: string } }) => <i data-symbol={name.ios} />,
}));
vi.mock("expo-image", () => ({
  Image: ({ source, blurRadius }: { source: { uri?: string }; blurRadius?: number }) =>
    source.uri ? <img src={source.uri} alt={blurRadius ? "blurred" : "sleeve"} /> : null,
}));
vi.mock("../lib/offline-mode", () => ({
  useIsOffline: () => mock.unavailableOffline || !!mock.local,
  useTrackUnavailableOffline: () => mock.unavailableOffline,
}));
vi.mock("../lib/downloads", () => ({
  downloadStore: {
    subscribe: () => () => {},
    coverUriFor: () => mock.local,
    albumCoverUriFor: () => undefined,
  },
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
  mock.unavailableOffline = false;
  mock.pressed = false;
  mock.width = 390;
  mock.play.mockClear();
});

it("resumes the latest track and requests one cover size for both layers", () => {
  const html = renderToStaticMarkup(<ResumeCard track={track} onPress={mock.play} />);
  expect(html).toContain('aria-label="Resume Intro by Lights"');
  expect(html).not.toContain(' disabled=""');
  expect(html).toContain('aria-disabled="false"');
  expect(html).toContain('alt="blurred"');
  expect(html).toContain('alt="sleeve"');
  expect(html).not.toContain('data-symbol="music.note"');
  const covers = html.match(/src="[^"]*\/api\/tracks\/latest\/cover\?size=\d+/g);
  expect(covers).toHaveLength(2);
  expect(covers?.[0]).toBe(covers?.[1]);
  mock.width = 800;
  const resized = renderToStaticMarkup(<ResumeCard track={track} onPress={mock.play} />);
  expect(resized.match(/src="[^"]*\/api\/tracks\/latest\/cover\?size=\d+/g)).toEqual(covers);
  mock.press();
  expect(mock.play).toHaveBeenCalledWith(track);
});

it("shows a music note on the sleeve without requesting missing artwork", () => {
  const html = renderToStaticMarkup(
    <ResumeCard track={{ ...track, has_cover: false }} onPress={mock.play} />,
  );
  expect(html).toContain('data-symbol="music.note"');
  expect(html).not.toContain("/api/");
});

it("uses the download for both layers when offline", () => {
  mock.local = "file:///cover.jpg";
  const html = renderToStaticMarkup(<ResumeCard track={track} onPress={mock.play} />);
  expect(html.match(/src="file:\/\/\/cover\.jpg"/g)).toHaveLength(2);
  expect(html).not.toContain("/api/");
});

it("dims an undownloaded track offline but keeps the explanation accessible on tap", () => {
  mock.unavailableOffline = true;
  const html = renderToStaticMarkup(<ResumeCard track={track} onPress={mock.play} />);
  expect(html).toContain("opacity:0.5");
  expect(html).not.toContain("/api/");
  expect(html).toContain('title="Not downloaded');
  expect(html).not.toContain(' disabled=""');
  expect(html).toContain('aria-disabled="false"');
  mock.pressed = true;
  const pressed = renderToStaticMarkup(<ResumeCard track={track} onPress={mock.play} />);
  expect(pressed).toContain("opacity:0.4");
  mock.press();
  expect(mock.play).toHaveBeenCalledWith(track);
});

it("disables playback for a removed TIDAL track", () => {
  const html = renderToStaticMarkup(
    <ResumeCard track={{ ...track, unavailable: true }} onPress={mock.play} />,
  );
  expect(html).toContain("Removed from TIDAL");
  expect(html).toContain('<button disabled=""');
  expect(html).toContain('aria-disabled="true"');
});
