import React, { type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { expect, it, vi } from "vitest";
import { TrackMenuPreview } from "../components/track-menu-preview";

vi.mock("react-native", () => ({
  View: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  Text: ({ children }: { children?: ReactNode }) => <span>{children}</span>,
  StyleSheet: { create: (styles: unknown) => styles, hairlineWidth: 1 },
  useWindowDimensions: () => ({ width: 390 }),
}));
vi.mock("../components/dock/dock-context", () => ({
  DOCK: { phoneMiniMargin: 20, miniHeight: 56 },
  useDockColors: () => ({}),
}));
vi.mock("../components/dock/dock-surface", () => ({ DockSurface: () => <b>glass</b> }));
vi.mock("../components/cover-art", () => ({ CoverArt: () => <b>artwork</b> }));

const track = { id: "track", title: "raw", duration_ms: 5000 };
const presentation = {
  title: "Clean title", artist: "Artist", subtitle: "Artist", dimmed: false, removed: false,
  accessibilityLabel: "Clean title by Artist", accessibilityHint: undefined,
};

it("keeps a bare preview root idle and uses the row's presentation on press intent", () => {
  const render = (active: boolean) => renderToStaticMarkup(
    <TrackMenuPreview track={track} presentation={presentation} active={active} />,
  );
  expect(render(false)).toBe("<div></div>");
  const active = render(true);
  expect(active).toContain("Clean title");
  expect(active).toContain("glass");
  expect(active).toContain("artwork");
  expect(active).not.toContain("raw");
});
