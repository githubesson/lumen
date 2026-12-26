# Native performance

The desktop workload uses the actual Rust page, playback, image and transport code. The server run starts the project's Go API and a private PostgreSQL database on the same machine. All data is generated or comes from the repository's fixtures. No production library, credentials or telemetry are needed.

## Real API run

The database holds 10,000 tracks, 834 albums, 200 artists, a 10,000-track playlist and 10,000 favorites. Each process loads Favorites, opens the playlist, reopens it three times and queues the whole library. The following are medians of 11 paired release runs against `ce6181a4`. Lower is better.

| Measurement | Before | After |
| --- | ---: | ---: |
| Whole client process, elapsed | 1,147 ms | 969 ms |
| Whole client process, CPU | 128.3 ms | 65.9 ms |
| Client peak RSS | 64.70 MB | 35.52 MB |
| First playlist open | 169.3 ms | 168.8 ms |
| First open, response bodies | 4,816,805 B | 4,816,805 B |
| Three unchanged revisits | 482.5 ms | 437.3 ms |
| Revisit response bodies | 14,450,415 B | 861 B |
| Play All, cold library | 286.5 ms | 168.7 ms |
| Play All requests | 50 | 20 |

The playlist handler still reads, encodes and hashes its result before returning HTTP 304. All nine revisit calls still run, including metadata and collaborators. Three 304s save 99.994% of the response body bytes, while the time saved on loopback is about 9%. The first open still fetches every row. The library uses larger pages, so it transfers roughly the same 2.96 MB. A recent, complete, matching local list can skip this fetch altogether.

## Workload measurements

These are 11-run release medians on Linux x86-64 in a VM with 10 vCPUs, 22 GiB of RAM and Rust 1.99.1. Timed sections exclude fixture setup. Process CPU and peak RSS include setup and any in-process HTTP fixture. MB is decimal. Disk sizes are logical file lengths. Network counts exclude headers, TLS and transport overhead.

| Operation | Before | After |
| --- | ---: | ---: |
| Select 100 playback starts in a 10,000-track artist list | 133.51 ms | 1.18 ms |
| Type and erase 70 artist filter inputs | 90.07 ms | 3.93 ms |
| Group 12,000 tracks into 3,000 albums | 26.35 ms | 0.77 ms |
| Fold 3,600 releases and copies into 3,000 tiles | 9.56 ms | 1.39 ms |
| Find one release's alternate versions | 9.16 ms | 0.088 ms |
| Sort 10,000 playlist titles | 6.11 ms | 3.26 ms |
| Reverse an already sorted title list | 6.09 ms | 0.0022 ms |
| Apply 16 pending playlist removals | 44.18 ms | 1.28 ms |
| Confirm 32 consecutive unfavorites | 61.91 ms | 7.11 ms |
| Queue a complete, recently loaded library | 25.02 ms | 0.38 ms |
| Load 32 covers in two views | 394.06 ms | 11.77 ms |
| Write a 128 MiB track to a local file | 140.84 ms | 67.99 ms |
| Seek and replay file audio | 9 requests | 2 requests |
| Seek and replay HLS segments | 18 requests | 7 requests |
| Process 20 s of stereo audio through the Vocal EQ | 37.61 ms | 27.51 ms |
| Resample 60 s of stereo audio from 44.1 to 48 kHz | 31.20 ms | 22.57 ms |

Queue timings end at selection and queue setup. Decoding to the first audio buffer stayed near 2.18 ms. The queue retains a shared playable snapshot and edits detach it as needed. A separate path that explicitly copies a borrowed slice went from 1.08 to 1.20 ms. Cover lookups after loading took 0.81 versus 0.84 ms for 3,840 lookups.

| Resource | Before | After |
| --- | ---: | ---: |
| Download peak RSS | 143.54 MB | 9.45 MB |
| Pending playlist edits peak RSS | 97.75 MB | 31.88 MB |
| Refresh an unchanged 40,000-track library, peak RSS | 42.15 MB | 26.64 MB |
| Same refresh, CPU | 34.05 ms | 25.24 ms |
| Add one favorite, response bodies | 3,291,100 B | 322 B |
| Cover requests | 64 | 32 |
| Cover response bodies | 1,833,248 B | 38,880 B |
| Cover cache files | 1,833,760 B | 39,136 B |
| New worker threads at idle app setup | 8 | 0 |

The cover test models the same albums in Playlist and Library, with 32 different URLs using the repository's `love-tattoos.webp` artwork encoded at JPEG quality 82. The server's 64 px thumbnail replaces the default 1,024 px response for these small rows. Different artwork will give different byte counts. Cache pruning uses a 256 MiB budget and runs on writes. Streaming a download leaves the media bytes on the network and disk unchanged.

The HLS reader trades memory for fewer requests. It retains up to eight entries within a 2 MiB data budget. The file reader can keep 256 KiB for nearby seeks. HLS peak RSS rose from 12.63 to 13.67 MB in the replay test. The idle ALSA fallback test measured 96 voluntary output-thread context switches per second before and zero after, over five paired runs with no audio device. This is separate from the test sink and from CPU use during playback.

The Windows workflow now packages the stripped thin-LTO `dist` profile. A MinGW packaging comparison during development reduced the executable from 67.51 to 33.23 MB, the portable ZIP from 23.30 to 14.43 MB and the installer from 17.22 to 11.13 MB. Both Windows profiles produced matching playlist captures under Wine. Production MSVC package sizes remain unmeasured. The ordinary Linux release binary grew from 59.20 to 59.84 MB.

## Artwork in a scrolling page

Rune builds more cards than fit on screen. Loading every mounted cover could exceed the 32 MiB decoded cache, even on a stationary page with 40 playlists at 2× scale. Each decode would then evict another cover and wake the view to request it again.

The [artwork scheduler](src/images/viewport.rs) collects the cards and rows that intersect the paint pass, including partial tiles and Rune's filter margin. The sidebar and main pane share that set. An offscreen row can reuse a cached bitmap without starting work. Waiting jobs that leave the set are discarded. Running jobs can finish and provide a warm cache on return. Header requests still go first. The tradeoff is less prefetch during scrolling.

The Playlists grid rounds the column's artwork size to the nearest 8 points for decoding. Layout stays exact. During a resize, the view keeps drawing the last ready square for the same source URL until the new size loads. If the request fails, the preview stays visible and the cached failure prevents repeated requests for that size. Both entries count against the same decoded cache budget. Changing the account or server clears the mapping.

Empty tiles load first unless keeping the old sizes alongside them would put the cache under pressure. In that case the scheduler shrinks the old squares first.

If the visible set itself would overflow the budget, the scheduler reduces the longest edges in steps while keeping smaller thumbnails at their requested size. Its estimate allows for square SVG mipmaps and reserves 2 MiB for a header. Raising the cap requires 20% spare room so scrolling a partial row away and back usually keeps the same sizes. Very large windows can therefore show softer artwork. The budget counts cached pixels only. It excludes the renderer, worker scratch space and encoded files.

Run `cargo test --locked images::viewport` from `native/` to exercise the real view and queued jobs with local images. The tests check visible bitmap children while workers are paused and between batches, reject repeated stationary work and check that another view after idle does not start more jobs. Synchronous headless captures load inline and bypass the interactive scheduler.

## Rendering and GPU selection

Rune already uses wgpu. The renderer now reuses a retained target between eligible draws and avoids submitting large runs of unrelated instances for small damage rectangles. Hover work is indexed when the tree changes. Headless sequences exercise the same partial renderer. The native UI builds only a window of large card grids and long discography shelves.

Five paired runs of 79 forced frames at 1280 × 820, 1×, dark appearance on Vulkan llvmpipe gave these medians. Time per frame is Rune's reported CPU-side p50. Elapsed time includes process startup, renderer creation, capture and PNG output.

| Scene | Frame before | Frame after | Elapsed before | Elapsed after |
| --- | ---: | ---: | ---: | ---: |
| Library scroll | 5.62 ms | 0.35 ms | 888 ms | 536 ms |
| Search, 500 cards and 120 songs | 5.41 ms | 0.23 ms | 875 ms | 465 ms |
| Playlist scroll | 5.95 ms | 0.21 ms | 886 ms | 463 ms |
| Favorites menu | 5.98 ms | 1.11 ms | 906 ms | 587 ms |

The forced sequence includes idle frames that a live window normally skips. Treat these timings as script costs. Display FPS requires a separate live-window measurement. The single-frame Home capture stayed around 0.4 seconds. Three of the four scripted scenes used 2–3 MB more peak process memory. The large search used 22.7 MB less and ended with 1,089 layout nodes instead of 4,815. A separate X11 window replay under Xvfb comparing the Rune changes alone showed a much smaller improvement, about 6.29 to 6.03 ms per drawn frame during pointer movement and scrolling.

All five final captures matched across builds. The verification pass compared 294 partial or reused frames against full redraws. In a separate stress check at a 12,000-point scroll offset, fractional rounding moved five placeholder letters at the artist/album boundary by 0.01 point in the layout dump. The scroll extent and card positions agreed. The other four sampled offsets matched pixel for pixel.

To check a specific GPU, run from `native/` with Python 3.10+ and the pinned Rust toolchain. Supply `--binary` to use an existing desktop executable. The probe needs no server or JavaScript dependencies.

```sh
python tools/bench-gpu.py --probe
python tools/bench-gpu.py --probe --adapter 4070
python tools/bench-gpu.py --adapter 4070 --verify --runs 5 --output out/gpu.json
```

The last command needs the `core` and `frontend` npm dependencies installed. It starts the fixture API on loopback. Use `--mock-port 4791` for an existing test instance, `--scale 2` for HiDPI, and `--before-binary PATH` to compare a second app executable. The helper requires matching adapter, frame count and final image hashes across runs. Verification runs separately from timing. `RUNE_PARTIAL=off` forces full redraws for diagnosis.

`--adapter` selects a case-insensitive adapter name substring for the child processes. An unavailable name fails explicitly. For a regular launch, set `WGPU_ADAPTER_NAME=4070` in the launching environment and use `RUNE_GPU_LOG=1` to report the selected device. The following commands use PowerShell.

```powershell
$env:WGPU_ADAPTER_NAME = "4070"
$env:RUNE_GPU_LOG = "1"
.\Lumen.exe
```

Leave the variable unset to use Rune's normal selection. The measurements here used a software adapter in a VM. A physical RTX 4070, battery use, hardware audio latency and macOS were not measured.

## Reproduce the client and API runs

Run from `native/` on Linux with the normal build dependencies, Git history containing `ce6181a4`, Python 3.10+, GNU time and FFmpeg. Use a quiet machine. The paired harness compiles the original tree from a temporary Git archive with the same test fixtures and counters, keeps the two Cargo target directories separate, warms both builds once and alternates their order. Each sample starts a fresh process with a private data directory. It saves raw samples alongside the corresponding `.before.json`.

```sh
cargo test --release --locked
python3 tools/bench.py --original --check --runs 11 --output out/native.json
python3 tools/bench.py --reference out/native.json --check --runs 7 --output out/recheck.json
bash tools/bench-server.sh --original --check --runs 11 --output out/server.json
python3 tools/bench.py --alsa --only perf_idle_output --original --check --runs 5
bash tools/test-rune.sh
```

The server script needs Go, curl, PostgreSQL tools and the pg_trgm extension. Use a non-root account. It creates a private Unix socket, temporary login and database, binds the API to loopback and tears them down on exit. The ALSA case requires development headers and uses an isolated configuration with no audio device. The Rune suite restores the omitted test assets from the pinned Cargo checkout. See [the vendoring notes](vendor/README.md).

CI runs the debug workload budgets and renderer verification. Budgets cover per-sample requests, transfer and cache sizes, worker creation and peak RSS for large downloads and rapid edits. Use `--reference` on a consistent host to catch median time and memory regressions. The default allowance is the greater of 30% or a noise floor of 0.25 ms for individual operations, 1 ms for process CPU and 3 MiB for peak RSS. Timing comparisons exclude process wall-clock startup. Paired DSP checks also require matching sample fingerprints.
