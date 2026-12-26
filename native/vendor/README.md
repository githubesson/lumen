# Vendored crates

## `rune/`: Rune's core crate, patched

[Rune](https://github.com/anomalyco/rune) (MIT, `rune/LICENSE`) at upstream rev
`4c72ab576426495e3bfa0696a5b745dd3abba0aa` (`crates/rune`, `dev` on 2026-11-21), the rev
`Cargo.toml` pins. Our `rune` git dependency is routed here by
`[patch."https://github.com/anomalyco/rune"]` in `native/Cargo.toml`; Rune's sibling crates
(`rune-core`, `rune-edit`, `rune-gpu`, `rune-image`, `rune-media`, `rune-motion`, `rune-spell`,
`rune-staging`, `rune-taffy`, `rune-text`, optional `procwatch`) still come from git at the same
rev, so our own `rune-motion` dependency unifies with the one vendored Rune uses.

Because Cargo ignores `[patch]` in dependencies, `native/Cargo.toml` also carries upstream Rune's
six `[patch.crates-io]` entries (`wgpu-hal`, `winit`, `sctk-adwaita`, `parley_engine`,
`accesskit_windows`, `accesskit_macos`), all resolved directly from git at the pinned rev.

Docs: upstream's `crates/rune/README.md` (also in the cargo checkout,
`~/.cargo/git/checkouts/rune-*/4c72ab5/crates/rune/README.md`).

### What was copied, and what was left out

Copied from `crates/rune`: `Cargo.toml`, `build.rs`, `src/`, and `shaders/` (including the 20
precompiled DX12 shaders under `shaders/dxbc/`); `LICENSE` from the repo root. Everything
`build.rs` or an `include_bytes!`/`include_str!` outside a test module reads is kept (the
`.metallib`s, `.wgsl`s, cursor `.png`s, and `.dxbc`s). `assets/` is omitted: upstream's TTFs
still sit in `crates/rune/assets/` in the git checkout, where `rune-text` reads them by relative
path when `embedded-fonts` is enabled (tests only here), so the vendored `rune` crate does not
need a second copy.

Left out, as the build doesn't need them: `README.md`, `examples/`, `tests/`, `assets/`, and the
in-source tests (every `src/**/tests/` directory, `*_tests.rs`, `tests.rs` and the `*_data/`
fixtures they read). Each of those modules is declared under `#[cfg(test)]`, so nothing else
changes. On Linux, run `bash tools/test-rune.sh` from `native/` to restore the missing tests
from the pinned Cargo checkout in a temporary directory, overlay the vendored code and run the
library suite. This is separate from Lumen's `cargo test`. See [PERFORMANCE.md](../PERFORMANCE.md).

`Cargo.toml` changes (needed to build outside Rune's workspace):

- `edition.workspace`/`license.workspace` → `edition = "2024"`, `license = "MIT"`.
- `{ workspace = true }` external dependencies → exact version and feature specs from upstream's
  root `Cargo.toml`.
- Path dependencies on sibling crates (`procwatch`, `rune-core`, `rune-edit`, `rune-gpu`,
  `rune-image`, `rune-media`, `rune-motion`, `rune-spell`, `rune-staging`, `rune-taffy`,
  `rune-text`) → `git = "https://github.com/anomalyco/rune", rev = "<the rev above>"`.
- `[lints] workspace = true` → the workspace's `[workspace.lints]` tables, inlined, plus
  `dead_code = "allow"` (cargo prints a path dependency's warnings).
- Dropped `[dev-dependencies]` (and their target tables), `[[example]]` and `[[test]]`.

### Bumping Rune

1. In a clone of Rune, check out the old rev, copy over it every file of `vendor/rune/src`
   that differs or is new (the test files left out stay upstream's), and commit: that commit is
   our patches. Cherry-pick it onto the new rev (or audit each `Lumen patch` hook directly);
   retire any patch upstream has since solved.
2. Copy the result's `crates/rune` as above (same exclusions, no empty folders), update
   `vendor/rune/Cargo.toml` for standalone building, and set the rev in `vendor/rune/Cargo.toml`
   and `native/Cargo.toml` (`rune`, `rune-motion`, `[dev-dependencies] rune`, and
   `[patch.crates-io]`). Keep `rust-toolchain.toml` in step with Rune's.
3. Check: `git status --ignored native/vendor` (make sure root `.gitignore` didn't hide a new
   upstream path), `cargo build`, `cargo test`, `cargo build --release --target x86_64-pc-windows-gnu`,
   `RUNE_PARTIAL=verify` in a live window, and reference scenes' `--snap` renders against the
   previous build and Chromium references (`tools/sweep.mjs`); explain each change from upstream's
   changelog (`changelog/unreleased/`).

#### Bump history

- **`59f0326` → `4c72ab5` (2026-11-21):**
  - **Retired two Lumen patches:** Windows steady-present hold (`STEADY` removed upstream in
    `2026-11-13-windows-no-steady.md`) and the native `embedded-fonts` gate (fonts moved to
    `rune-text` and gated natively in `2026-11-12-binary-backends-fonts.md`).
  - **Dependency & binary wins:** Linux D-Bus switched from `zbus 6` + `tokio` to `zbus 5.19` +
    `async-io` (unifying with Lumen's MPRIS and `accesskit_unix` and dropping `tokio` entirely);
    Windows dropped the Vulkan fallback (`ash`), ICU4X CJK word dictionaries (uses Windows'
    `icu.dll`), and `keys-overlay` (cutting stripped Windows `lumen.exe` by ~13 MB, from 61.7 MB
    `dist` down to 48.7 MB even in non-LTO `release`). `tooling` stays enabled on `rune` so
    release builds keep `--snap`/`--tree`/`--script` for CI and `tools/sweep.mjs`.
  - **Visual improvements:** Upstream switched default text on Windows/Linux to `WindfoilChromium`
    (`2026-11-09-text-windfoil-default.md`), made exact line heights and 1/64 px text widths/origins
    default (`2026-11-08-exact-lines-default.md`, `2026-11-14-text-exact-origin.md`,
    `2026-11-14-text-width-64.md`), aligned resting SVG icons and hairline strokes with Chromium
    (`2026-11-11-icon-grid.md`, `2026-11-11-icon-hairline.md`, `2026-11-12-icon-rect.md`), and
    moved uber/backdrop/corner shaders to exact `@builtin(position)` pixel centres
    (`2026-11-20-shader-exact-pixel-center.md`). Every one of 17 tested scenes with Chromium
    references improved against Chromium by 0.04–0.71 points (>32/255), with zero regressions.
- **`4ca6835` → `59f0326` (2026-11-07):** brought DirectWrite text on Windows, borders drawn over
  fill and snapped to device pixels, and luminance-keyed Linux gamma with smoothing off.

### Patches

Every hook in an upstream file carries a `Lumen patch` comment; `grep -rn "Lumen patch"`
finds them all.

#### Artwork visibility

`El::on_paint` reads Rune's existing clipped paint decision, including the filter margin, after
the final paint pass. The node flag pass indexes observers. They run in reverse tree order so
Lumen can collect a whole window of visible covers before scheduling work, including virtual rows
on scroll-only frames. The hook takes shared state and queues no action or commit. The half-area
threshold and transition semantics of `on_visible` stay unchanged. Lumen exercises the hook in
[`src/images/viewport.rs`](../src/images/viewport.rs).

#### Hover and press tracking

`src/runtime/commit/prune.rs` collects hover groups, exclusive and shared hover targets,
press tracks and listener presence during the existing node flag pass. The interaction passes in
`src/runtime/input/hover.rs` visit candidates in tree order. They check exiting ancestors only
for actionable changes or custom animations. Temporary trees used during focus changes fall back
to the full scan. `src/runtime/types.rs` invalidates the index when the node list changes.

`src/runtime/paint/build.rs` refreshes the geometry-to-node mapping on the first paint after
commit or pruning. Debug builds verify the mapping every frame. `src/runtime/paint/keep.rs`
reserves the scratch array for checking retained subtrees only when those checks run.

#### Rounded clips settle per corner instead of opening layers

An instance carries one clip rectangle whose corners may round. Upstream drops a rounded mask
only when the clip lies wholly in one of the mask's central strips; any other clip that isn't
exactly the mask opens an offscreen layer (an Rgba16Float target, its own render pass, then a
composite), and so does an element that rounds its own clip inside another rounded clip. In
Lumen that put the whole main panel (`main`, rounded inside the window's rounded `app`) and
the whole page (the scroll viewport, cut below the topbar) into layers every frame, plus one
per track row (a `clip_rounded(0.0)` column). Scrolling the Tracks list drew 10–16 layers a
frame, two of them window-sized.

`src/runtime/paint/round_clip.rs` (new) settles each corner of a mask against the rectangle
the element and its subtree paint in: the clip, narrowed by the element's own rounded clip.
A corner whose square that rectangle misses, or whose arc it clears by the shader's half-pixel
antialiasing (`clip_alpha` in `clip.wgsl`), becomes square; a corner it shares keeps its arc,
now on the rectangle itself. Only an arc that crosses the rectangle elsewhere still opens the
layer. Rounded rectangles are convex, so clearing an arc is a farthest-point test on the
rectangle's own corner arc.

Hooks in upstream files:

- `src/runtime/paint.rs`: `pub(super) mod round_clip`.
- `src/runtime/paint/build/layers.rs`: `settle_rounds` replaces the central-strip `strip_round_mask`
  helper before the backdrop blur (for elements with `backdrop_blur > 0.0`, settling only the
  inherited mask before `push_backdrop_blur` and then settling `own_round` afterward so the blur
  never loses an ancestor arc it still needs).

#### Cross-platform partial window redraws (with transparent-window clear & Windows `Present1`)

Upstream added Windows-only partial frames (`render/damaged.rs` + `window/win32/damage.rs`), but
its clearing quad uses the premultiplied-alpha draw pipeline (which cannot clear Lumen's
`transparent: true`, `[0, 0, 0, 0]` clear-colour window), skips partial redraws whenever a frame
contains blurred layers (lyrics) or backdrop blurs (command palette), and does not run on Linux or
macOS.

`src/render/partial.rs` (new) gives each window on every platform a canvas texture that keeps the
last frame's pixels. Each frame compares its instances with the last frame's (reusing the previous
frame's cached `Analysis`, and skipping analysis, redraw, and `prev` copying on byte-identical
frames with no dirty image atlas rows, while still copying the retained canvas to the drawable).
The screen areas of what was added, removed or changed (using upstream's WGSL-derived
`Instance::damage_quad_bounds`), a changed layer marker's whole scope, and images whose atlas rows
were rewritten are gathered and merged into up to 8 rectangles; blur reach is checked iteratively
against the merged rectangles so merging or hulling can never expand a rectangle over an unreached
backdrop blur. Each rectangle is cleared with a dedicated `BlendState` = replace shader (correctly
clearing transparent pixels) and redrawn under a scissor in paint order. For small redraws,
`Analysis::draw_ranges` skips runs of at least 32 root instances outside the damage. It preserves
complete layers and all backdrop dependencies. `ActivePass` keeps every nested scissor inside
the rectangle, including across owned backdrop-blur splits. On Windows, `render_window_frame` maps `Partial::draw`'s result
into `prepared.present_rect` so DX12 presents via `Present1` dirty rects (tracking
`configure::generation` in `Partial`'s key so a fresh or rebound swap chain always presents whole
first).

An instance inside layers reaches the screen through each one: blurred layers spread damage by
their blur's reach and turned layers turn it, so damage inside them stays local. A backdrop blur
that any merged damage rectangle reaches joins the damage and redraws as one rectangle on an owned
pass; a blur missed by the active scissor skips its backdrop copy and blur pyramid early. Only what
can't be bounded draws whole: compositors, GPU springs, native surfaces/materials, effect slots,
cached subtrees, new/resized/reconfigured canvases, changed key parameters (size, format, clear
colour, sRGB blending, scale, glyph atlas resets, swap-chain generation), and damage over 85% of
the window.

Swap-chain drawables receive a copy of the retained canvas. A private premultiplied surface
without a corner post-pass can retain pixels in place. Multi-frame headless captures also use
their persistent render target directly, with the same invalidation rules as windows. Replacing
the view forces a full redraw even if the dimensions have stayed the same.
Partial clears upload the colour uniform only when it changes. When the window goes out of
sight, `src/window/host/lifecycle.rs` releases the canvas, its blit binding and the saved
geometry before draining the GPU queue. The pipelines survive, and the first frame back
recreates the target and draws it whole.

`RUNE_PARTIAL=off` draws every frame whole. `verify` compares each partial or reused frame
with a full render and reports differing pixels. `stats` prints per-second redraw statistics.

Hooks in upstream files:

- `src/render.rs`: `pub(crate) mod partial`.
- `src/tooling/headless.rs` and `src/tooling/headless/frame.rs` retain the target for sequences
  without overlays or compositors. Input, updates, uploads and timed readbacks still run. The
  conversion to straight alpha runs when pixels are requested.
- `src/render/backdrop_blur.rs`: check `pass.scissor()` before `pass.split(...)` so blurs outside
  the active damage bound skip the backdrop copy and pyramid passes.
- `src/render/instance.rs`: expose `Instance::damage_quad_bounds` on all platforms (not only Windows).
- `src/render/pass.rs`: `OpenPass::bound`, `ActivePass::bounded`; `set_scissor`, `scissor` and the
  pass a backdrop split re-opens stay inside the damage bound.
- `src/window/surface/win.rs`, `src/window/host/create.rs`, `src/window/win32/cpu_frame.rs`:
  `Win::partial`, created with the window, reset on `Host::reattach` (new GPU device), and
  invalidated on `Host::rebind_alpha`.
- `src/window/host/render.rs`: capture `image_dirty` before `upload_images`; non-compositor frames
  draw through `Partial::draw` (bypassing upstream's Windows `l.native.damage` to avoid a second
  retained canvas, and mapping `Partial::draw`'s result into `prepared.present_rect` for Windows
  `Present1`); compositor frames invalidate the canvas.

#### Resting during playback and minimisation

`src/window/surface/presented.rs` records the view commit of a settled frame. In
`src/window/host/draw.rs` two settled frames with the same commit count as a repaint.
`src/window/state/rest.rs` keeps the idle deadline through these repaints, so a live
playback clock can tick while the renderer and the app release unused artwork and layer
targets. Motion and new commits start a fresh deadline. Low memory can shorten it.

`src/window/host/events.rs` checks the native minimised state on resize. Windows can
report a nonzero client area when minimising a frameless window. That event releases
offscreen resources and suspends drawing until the window returns.

#### Idle pointer motion on Linux X11

In `src/window/host/events.rs`, a focused X11 window can keep its last presentation
for an ordinary pointer move. `src/runtime/input/hover.rs` checks the drawn hit regions,
links, help targets and hover styles at both points. Capture, moving layout and
pending work keep the usual redraw path. The host still delivers the move, checks
again for queued handlers, updates and due timers, and applies the cursor. Only the
move's own redraw request can be omitted. Exposure events and scheduled wakes still
run independently. Wayland keeps its existing frame callback and stall handling.

Run `bash tools/test-rune.sh idle_pointer_tests` from `native/` for the focused tests.

#### Unchanged pointer frames on Windows

In `src/window/host/events.rs` and `src/window/surface/pacing.rs`, pointer motion in a
resting window can use the same comparison as a quiet timer frame. Input and hover
handlers still run. If the result matches the last presented frame, the window skips
acquiring and presenting a drawable. An already requested ordinary paint stays ordinary,
and pointer motion never arms a timer deadline.

#### Unchanged pointer frames on macOS

AppKit's `drawRect:` and winit's queued redraws both arrive as `RedrawRequested`.
In `src/window/host/events.rs` and `src/window/surface/redraw.rs`, an idle move
can leave a pointer frame pending without requesting a paint. A real paint
consumes the pending move. A regular request supersedes it in either order.
Capture, queued handlers, animation and compositors keep their ordinary redraws.

After winit dispatches paints, `src/window.rs` and `src/window/host/any_host.rs`
run any remaining pointer frame before cursor and accessibility updates.
`src/window/host/draw.rs` uses the quiet frame comparison, carrying the move
across a display-link wait. It still steps the runtime and synchronizes the
platform cursor. Only a matching frame skips drawable acquisition and presentation.
The pointer has no timer deadline.

#### Windows frame pacing across resizes

`src/window/win32/slot.rs` polls the DXGI frame latency handle even on the first frame after
a swap chain is created or reconfigured. `ResizeBuffers` can preserve the semaphore. Leaving
its signal unconsumed on each resize lets the next animation submit many frames ahead, and
wgpu retains the extra D3D12 command allocators when the window goes idle. Only a frame
already queued on the current generation can make the next frame wait.

#### Return activates a focused element link

Return went to a focused rich-text link, a `focus_highlight` row or a list item, but not to an
element with `role("link")` (a sidebar nav item, a breadcrumb, Home's "Jump back in" cover): Tab
drew its ring, and Return pressed the window's default button instead, or nothing.
`RuntimeCore::takes_return` now counts `role == "link"` too.

Hooks in upstream files:

- `src/runtime/input/focus.rs`: `takes_return`.

#### Wayland: poll past a frame the compositor never answers

A Wayland compositor may stop sending frame callbacks to a window it doesn't show (another
workspace, hidden or minimised) without reporting it occluded, so winit never delivers the redraw
asked for. Upstream's `TimerFrame::stalled` now handles due timers on covered Wayland surfaces,
but `AppHandle::wake` (used by MPRIS and media keys) still asks for a frame without polling until
that frame arrives. `src/window/redraw_watch.rs` (new) notes when a frame asked for a wake or
timer goes unanswered; once it is 250 ms overdue, the host polls without it (using `covered_wake`
on a shown window so accessibility tree updates continue, and advancing `TimerFrame::stalled_again`
when due), once at that deadline and then at each wake and due timer, while still asking for the
frame. Each of those polls also drops the runtime's loop wake (`RuntimeCore::drop_loop_wake`), so
an on-screen loop (e.g. a spinner) doesn't poll at ~60 Hz while hidden. The first frame that
arrives, or hiding/releasing/recreating the window, clears the watch. Only Wayland arms the watch.

Hooks in upstream files:

- `src/window.rs`: `mod redraw_watch`.
- `src/window/host.rs`: `Host::redraw_watch`.
- `src/window/host/app.rs`: `covered_wake` returns `bool` (`stale`).
- `src/window/host/any_host.rs`: `new_events_in_turn` runs the overdue frame's poll (taking
  `covered_wake` + `timer_frame.stalled_again` for a shown stalled window and dropping the loop
  wake), and timer frames arm the watch; `wake_deadline` wakes for it.
- `src/runtime/motion/timer_wake.rs`: `RuntimeCore::drop_loop_wake`.
- `src/window/host/lifecycle.rs`: `poll_hidden` polls a shown window whose frame is overdue
  (dropping the loop wake); `drain`'s `WakeWork::Paint` arms the watch; `hide` and `release` clear
  it.
- `src/window/host/create.rs`: `try_create` clears any prior watch state.
- `src/window/host/events.rs`: `RedrawRequested` clears it.

#### Empty blurred-layer elision in `end_layer`

`src/render/instance.rs` (`end_layer`): upstream already elides empty non-cached layer scopes that
carry a turn or cutout; this patch extends empty non-cached elision
(`primitives + videos == 0 && scope.params[3] == 0.0`) to layers with `blur > 0.0` (e.g.
off-screen blurred lyrics lines), additive blend, or rounded/faded clips, since an empty layer
composites transparent black.
