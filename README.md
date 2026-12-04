# amcore-go

**`amcore-go`** (`github.com/AMDL-Web/amcore-go`) is the unified, pure-Go (`CGO_ENABLED=0`) Apple Music core library shared across downloaders, desktop players, MCP/CLI tools, and wrapper clients.

## Design Principles

1. **Strict `CGO_ENABLED=0` across all platforms** — Zero CGo, zero Rust/FFI toolchains, and zero mandatory external binaries (`ffmpeg` / `MP4Box`) for FairPlay decryption, Widevine L3 CDM, HLS parsing, lyrics conversion, MP4 streaming/re-fragmentation/ALAC repair, and animated cover decoding.
2. **Strict dependency hygiene & module isolation**:
   - The root module (`github.com/AMDL-Web/amcore-go`) keeps dependencies minimal so headless CLI/server consumers remain tiny and auditable:
     - `fairplay`, `widevine`, `hls`, `lyrics`, `wrapper`: **Go standard library only** (zero third-party imports).
     - `ampapi`: stdlib + `golang.org/x/time/rate` + `amcore-go/hls`.
     - `mp4`: stdlib + `github.com/Eyevinn/mp4ff` + `amcore-go/fairplay`.
     - `amhelper`, `cmd/amhelper`: stdlib + internal `amcore-go/{fairplay,widevine,hls,mp4,wrapper}` only (zero additional third-party deps).
   - Heavyweight runtime/platform dependencies (`wazero`, `purego`, embedded decoder WebAssembly) are isolated inside the independent nested Go modules `github.com/AMDL-Web/amcore-go/motionvideo` and `github.com/AMDL-Web/amcore-go/player` so importing `amcore-go` never pulls them in.
3. **Zero UI framework dependencies** — Every package (including `motionvideo`) is completely UI-agnostic. Desktop apps using `mygo/ui`, Wails, Gio, or Ebiten wrap `motionvideo.Decoder` with a few lines of glue.
4. **Hardened defaults** — HTTPS-only + allowed-host credential pinning on both initial requests and redirect hops (`ampapi`), single-flight token/key deduplication, 429 cooldown gates, atomic `0600`/`0700` disk caches, and bounded response/file readers.

---

## Package Inventory

### Root Module (`github.com/AMDL-Web/amcore-go`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`fairplay`** | None (stdlib only) | Verified AES-128-CBC `(key, iv)` extraction from x86_64 and arm64 FairPlay white-box templates (3-block / 48 B self-verification with transparent white-box fallback), runtime-dispatched multi-block hardware assembly kernels (`amd64`: 8-way AES-NI, 16-way AVX2 VAES, 32-way AVX-512 VAES; `arm64`: 8-way ARMv8 Crypto; `-tags purego` portable fallback), canonical `arch:"aes128cbc"` / additive `aesKey`/`aesIv` wire support, `Template.FastPath()`, and `Template.CompactJSON()` (~81 B). |
| **`widevine`** | None (stdlib only) | Pure-Go Widevine L3 CDM (`DefaultDevice`, `ParseWVD`, `ParseWVDBase64`, `NewSession`, `NewSessionFromPSSH`, RSA-PSS-SHA1 challenge signing, RSA-OAEP-SHA1 + AES-CMAC + HMAC-SHA256 + AES-128-CBC license parsing). |
| **`hls`** | None (stdlib only) | Unified Apple Music HLS master & media playlist parsing: audio stream selection (`ParseAudioMaster`, `PickAudio`, codec/bit-depth/sample-rate scoring), multi-DRM-safe FairPlay & Widevine AAC-LC media playlists (`ParseMediaPlaylist`, `ParseAACLCMedia`, RFC 8216 §4.3.2.2 implicit `#EXT-X-BYTERANGE` offsets), and animated-cover video playlists (`ParseVideoMaster`, `PickVideoByBounds`, `PickVideoByShortSide`, `ParseVideoMedia`). |
| **`lyrics`** | None (stdlib only) | TTML parser and formatter for synced line, syllable (word-by-word), background vocal, translation, and romanization tracks (`ParseTTML`, `FormatLRC`, `FormatEnhancedLRC`, `FormatSRT`, `FormatTTML`). |
| **`wrapper`** | None (stdlib only) | Client for `AMDL-Web/native-lite` and `wrapper-lite` / `wrapper-manager` v2: configurable connection & priority permit lanes (`playback`/`manifest`/`data`), Bearer vs JSON envelope 401 distinction, capability-gated `/key?format=aes128cbc` compact key negotiation, per-instance `keyEpoch` tracking + `ClearTemplates()`, in-memory LRU + compact ~81 B disk `TemplateStore` (`DirStore`) with pinned prefetch key, parallel in-process FairPlay decryption, multi-account token lookup, and 2FA login flow. |
| **`ampapi`** | `golang.org/x/time` | Hardened Apple Music AMP API & WebPlayback client: automatic web-player JWT scraping + single-flight refresh + `RunTokenRefresher`, shared `RequestGate` (semaphore + rate limiter + 429 Retry-After cooldown + 1x POST retry), initial-hop & redirect credential pinning (`AllowedAPIHosts`, HTTPS-only), catalog/search/album/playlist/artist/motion-artwork/lyrics APIs, multi-account `AccountStorefront` cache, `EnhancedHLSSatisfiesMaxRate` optimization, and `PlaybackError` code classification. |
| **`mp4`** | `github.com/Eyevinn/mp4ff` | Pure-Go ISO BMFF / fragmented MP4 pipeline: init segment preparation & encryption stripping (`PrepareInit`, `InspectInitEncryption`, `SkipPriming`), zero-allocation pooled streaming FairPlay CBCS & Widevine CENC decryption with direct `moof`-relative in-place `OutputPassthrough` and direct ISO BMFF `OutputRefragment` (`DecryptStream`), ALAC/AAC decryption plausibility checks (`PlausibleALAC`, `PlausibleAAC`), ISO/IEC 14496-12 `ludt` loudness / Sound Check (`ReadLoudness`), and pure-Go ALAC packet terminator repair & layout verification (`RepairALACTerminators`, `VerifyMP4Layout`). |
| **`amhelper`** | None beyond sibling `amcore-go` pkgs | Unified local loopback playback proxy (`Config`, `Server`, `Start`, `BaseURL`, `Secret`, `SetWrapper`, `Close`) bound to `127.0.0.1` under an unguessable 128-bit secret prefix. Consolidates the previously forked `ringo` and `mygo-music-apple-music` helpers (~63.7% LOC reduction), delegating FairPlay/Widevine/HLS/fMP4/wrapper operations to sibling packages with server-context-bound background goroutines. Routes: `/health`, `/status`, `/wake`, `/accounts`, `/token`, `/find/{id}`, `/prepare/{id}`, `/song/{id}.m4a`, `/aac/{id}`, `/aac/{id}.m4a`, `/widevine/challenge`, `/widevine/keys`, `/cover/{name}`, `/upload/{id}`, `/upload/{id}.m4a`. |
| **`cmd/amhelper`** | None beyond `amhelper` | Drop-in `CGO_ENABLED=0` CLI binary wrapping `amhelper`: reads JSON config from stdin, prints `{"port","secret"}` to stdout, and shuts down cleanly on stdin EOF or `SIGINT`/`SIGTERM`. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/motionvideo`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`motionvideo`** | `mp4ff`, `purego`, `wazero`, `amcore-go/hls` | UI-agnostic, `CGO_ENABLED=0` Apple Music animated-cover video decoder, HLS fetcher, and disk LRU cache. Exports `Frame{Image *image.RGBA, Duration time.Duration}` and `Decoder{Next, Rewind, Close}`. Uses macOS AVFoundation hardware decoding + Accelerate SIMD `vImagePermuteChannels_ARGB8888` via `purego` (`Play` / `PlayFile`), falling back to embedded `wasm/h264.wasm` (libavcodec compiled to WebAssembly) via `wazero` on `amd64`/`arm64` with optional disk compilation caching (`SetCacheDir`). Reuses `amcore-go/hls` for variant selection (`FetchByBounds`, `FetchByShortSide`, `DownloadByBounds`, `DownloadByShortSide`) and ships an atomic LRU `Cache`. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/playback`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`playback`** | `amcore-go` root only | The shared “song + quality → playable stream” resolver consumed by Ringo and the MyGo Music plugin helper. Apps inject their own token providers, storefront, HTTP/API policy, wrapper endpoint and amhelper base, keeping account renewal and security policy outside the core. It persists bounded `0600` AAC song/key state, Widevine content keys by KID, audio traits and negative FairPlay answers in its cache directory. It is deliberately independent of `player`: resolution returns plain stream data and the app/player glue opens it. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/activity`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`activity`** | None (stdlib only) | Shared MusicKit play-activity reporter. Apps feed real player positions and the container a song plays from; the reporter owns start/end event ordering, MusicKit end reasons, scrub pairs, duration memory, flush semantics, token providers, on/off policy and one-event-per-request POSTs to Apple's activity service. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/wrapperhost`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`wrapperhost`** | `amcore-go` root only | Shared local/remote wrapper host and `NativeHub` multi-account supervisor for `native-lite` CLI v2. Manages per-account `native-lite-server` lifecycles with crash recovery, propagates and intersects `capabilities.keyFormats` across instances, keeps embedded `amhelper` synchronized, serves the secret-prefixed loopback sign-in page, exposes native-window and direct Apple Account login APIs, selects wrapper accounts strictly by instance ID or Apple ID (never region), and owns token refresh timing through `AccountToken`. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/player`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`player`** | `purego`, `wazero`, `mygo` audio decoders, `amcore-go/mp4` | UI-agnostic, `CGO_ENABLED=0` progressive playback engine for ALAC, AAC-LC and HE-AAC in MP4. `Engine` is the shared orchestration core: it downloads progressively to memory or an opt-in bounded disk cache, decodes as bytes arrive, opens and prefetches one track ahead, activates/pauses/resumes/seeks playback with optional fades, applies Sound Check / loudness gain and a perceptual volume curve, can follow the output device's sample rate, optionally measures a recent 24-band spectrum, and reports started, buffering, natural-end, error and format events through callbacks rather than a UI framework. |
| **`player/audio`** | `purego` | Mixer and system audio output for macOS, Linux and Windows, originally MyGo's MIT-licensed `audio` package, with device sample-rate matching/restoration, seamless sample-rate switching, pause-at-0ms where supported, seeking and time stretching. Its MIT license remains in `player/audio/LICENSE`. |
| **`player/heaac`** | `wazero`, `mygo` AAC decoder packages | HE-AAC decoding through FFmpeg's AAC decoder compiled to `wasm/aac.wasm` and run with `wazero`. AAC-LC continues to use MyGo's Go decoder. The embedded FFmpeg parts are LGPL-2.1-or-later; `player/heaac/wasm/build.sh` rebuilds the exact decoder from pinned FFmpeg sources, and `player/heaac/wasm/LGPL-2.1.txt` carries the license text. |

---

## How Consumers Use `amcore-go`

- **`apple-music-downloader` (AMDL CLI / Web / Desktop)**:
  - **CLI & Backend** imports root packages (`ampapi`, `hls`, `lyrics`, `fairplay`, `widevine`, `wrapper`, `mp4`) — replacing bespoke playlist parsers, TTML converters, Widevine/FairPlay plumbing, `MP4Box`/`ffmpeg` ALAC repair subprocesses, and wrapper connection management with one zero-CGo Go core.
  - **Desktop (`amdl-desktop`)** additionally imports `github.com/AMDL-Web/amcore-go/motionvideo` to decode animated covers in-process via AVFoundation (macOS) or `wazero` WASM (Windows/Linux), eliminating per-cover `ffmpeg` subprocesses while reading directly from its disk cache via `PlayFile`.
- **`ringo` (native desktop Apple Music player)**:
  - Imports `amhelper` directly in-process (`amhelper.Start` + `SetWrapper`) alongside `ampapi` and `lyrics` for FairPlay/Widevine streaming decryption, 1s fMP4 re-fragmentation, track+album Sound Check loudness (`tlou`+`alou`), resumable CDN Range streaming, and blobstore covers/uploads; imports `motionvideo` wrapped in a 5-line `mygo/ui.VideoDecoder` adapter; imports `player` for progressive cached playback, queue-ahead opening, fades, spectrum measurement, starvation detection and system audio output.
- **`mygo-music-apple-music` (Electron / Node native plugin)**:
  - Spawns the `cmd/amhelper` binary directly (exact stdin JSON → stdout `{"port","secret"}` handshake and full route compatibility, while `playback` performs Widevine licensing in Go), or embeds `playback` plus `player` for the helper's resolution and playback engine with `CGO_ENABLED=0` across macOS, Linux, and Windows.
- **`wrapper` / `wrapper-manager` tooling & MCP servers**:
  - Imports `wrapper`, `ampapi`, `hls`, and `lyrics` with minimal transitive dependencies (zero `mp4ff`, zero `wazero`, zero `purego`).

---

## Performance Benchmarks

All decryption paths verify byte-for-byte plaintext parity against the original FairPlay white-box evaluator (and automatically fall back to white-box evaluation if a template ever fails 3-block self-verification).

### 1. Cross-Platform Hardware Assembly vs `-tags purego` (`go1.27.3`, `-benchmem -benchtime=500ms`)

| Benchmark | Linux `amd64`<br>(Ryzen 9 9900X, 12C/24T, AVX-512 VAES) | macOS `arm64`<br>(Apple M4 Pro, 12C, ARMv8 AES) | Windows `amd64`<br>(Core i7-11800H, 8C/16T, AVX-512 VAES) |
| :--- | ---: | ---: | ---: |
| **`fairplay.DecryptSample/4KiB`** (1C, `0 B/op`) | **49,388 MB/s** vs 478 MB/s (**103.3×**) | **18,374 MB/s** vs 466 MB/s (**39.4×**) | **21,379 MB/s** vs 294 MB/s (**72.8×**) |
| **`fairplay.DecryptSample/64KiB`** (1C, `0 B/op`) | **41,471 MB/s** vs 478 MB/s (**86.9×**) | **18,423 MB/s** vs 480 MB/s (**38.4×**) | **16,231 MB/s** vs 291 MB/s (**55.8×**) |
| **`fairplay.DecryptSample/1MiB`** (1C, `0 B/op`) | **15,084 MB/s** vs 472 MB/s (**32.0×**) | **16,650 MB/s** vs 477 MB/s (**34.9×**) | **12,171 MB/s** vs 307 MB/s (**39.6×**) |
| **`fairplay.DecryptSampleParallel/64KiB`** | **476.4 GB/s** vs 5.61 GB/s (**84.9×**) | **152.1 GB/s** vs 4.24 GB/s (**35.9×**) | **133.4 GB/s** vs 1.93 GB/s (**69.0×**) |
| **`mp4.DecryptStreamFairPlay/Passthrough`** | **21,318 MB/s** vs 470 MB/s (**45.4×**) | **11,540 MB/s** vs 438 MB/s (**26.3×**) | **9,432 MB/s** vs 305 MB/s (**30.9×**) |
| **`mp4.DecryptStreamFairPlay/Refragment`** | **19,646 MB/s** vs 471 MB/s (**41.7×**) | **10,360 MB/s** vs 439 MB/s (**23.6×**) | **9,133 MB/s** vs 300 MB/s (**30.5×**) |
| **`fairplay.ParseTemplate`** (`Compact` vs `LegacyX86`) | **402.6 ns** vs 56,719 ns (**140.9×**) | **433.2 ns** vs 54,685 ns (**126.2×**) | **821.8 ns** vs 82,508 ns (**100.4×**) |

On Apple M4 Pro (`darwin/arm64`), offline 64 KiB decryption against a real 218,889 B arm64 FairPlay template drops from **`87.10 ms`** (lifted `arm64Block` white-box) to **`5.38 µs`** (**16,204×**).

### 2. Same-Host Comparison vs `SyngUp/Temari` (Rust `cdylib`) & Legacy `amcore-go v0.1.3`

Measured on the same host (AMD Ryzen 9 9900X 12C/24T, Linux x86_64, `CGO_ENABLED=0`) against the same golden Apple Music ALAC sample (`track_1720704575_s1`, `9,354 B/sample`, legacy template `55,070 B`), comparing official [`SyngUp/Temari`](https://github.com/SyngUp/Temari) (`85c67622`, Rust `1.97.1` LTO `cdylib` / Go `purego`) against `amcore-go` + `native-lite` (all plaintexts verified bit-for-bit equal, SHA-256 prefix `d899b6ebd202b2d6`):

| Workload | `SyngUp/Temari` (Rust `cdylib` / `purego`) | `amcore-go` + `native-lite` | Speedup / Reduction |
| :--- | ---: | ---: | ---: |
| **`/key` payload / `DirStore` entry** | `55,070 B` | **`119 B`** (`/key?format=aes128cbc`) / **`81 B`** (`DirStore`) | **463×** wire / **680×** cache (macOS arm64: **1,840×** / **2,702×**) |
| **Template parse / init** | `204.6–205.6 µs` (55 KB) | **`59.7 µs`** (legacy 55 KB) / **`0.40 µs`** (compact 81 B) | **3.4×** legacy / **516×** compact |
| **Single sample (`9,354 B`, 1C)** | `104.5 MB/s` (`89.5 µs`) | **`64,583 MB/s`** in-place / **`13,707 MB/s`** alloc+copy | **618×** in-place / **131×** alloc+copy |
| **40 MiB ALAC track batch (`4,484` samples)** | 24T pool: `1,204–1,256 MB/s` (`33.4–34.8 ms`) | **1C** in-place: **`33,471 MB/s`** (`1.25 ms`)<br>24C alloc+copy: **`17,637 MB/s`** (`2.38 ms`) | **26.6×** (1C vs 24T)<br>**14.0×** (same alloc semantics)\* |
| **40.2 MiB fMP4 streaming (`mp4.DecryptStream`)** | `Temari` bare sample stream (no MP4): `41.99 ms`<br>Wired into `mp4.DecryptStream`: `113.3 ms` (Passthrough) / `397.8 ms` (Refragment) | Full fMP4 demux + FairPlay + mux:<br>**`2.28 ms`** (Passthrough) / **`2.59 ms`** (Refragment) | **49.6×** (Passthrough)<br>**153.3×** (Refragment)<br>**16–18×** faster than bare stream |

> **Fairness notes**:
> - \* The 40 MiB batch fits inside the Ryzen 9 9900X 64 MiB L3 cache; DRAM-bound 1 MiB single/parallel benchmarks are shown in Table 1 (`15.1 GB/s` 1C / `25.7 GB/s` 24C).
> - If an adversarial or future non-linear template ever triggers the pure-Go white-box fallback (`74.1 MB/s` at 64 KiB 1C), `Temari`'s LTO Rust white-box (`107.7 MB/s`) is ~1.45× faster on that fallback path.
> - Real-world wall-clock track latency still includes Apple's remote FairPlay license RTT (~0.4–1.4 s on cold miss) and CDN download time; these optimizations eliminate the local decryption, MP4 re-serialization, and key-transfer overhead.

---

## Building & Testing

Root module:

```bash
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...
```

Nested `motionvideo`, `playback`, `activity`, `wrapperhost` and `player` modules:

```bash
cd motionvideo
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...

cd ../player
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...
```

Run the same `go vet`/`go test` pair in `playback`, `activity` and `wrapperhost`. The nested modules are normally tested through a consumer `go.work` until their first public tags exist.

Cross-compilation verification (zero CGo required):

```bash
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go vet ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./...
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go vet ./...
```

---

## License

Licensed under the **GNU Affero General Public License v3.0 (AGPL-3.0)** — see [LICENSE](LICENSE).

Portions of `fairplay/` are translated from [Temari](https://github.com/WorldObservationLog/Temari) (MIT License; copyright notice preserved in `fairplay/doc.go`).

`player/audio/` began as [MyGo](https://github.com/egoist/mygo)'s MIT-licensed `audio` package; its license remains in `player/audio/LICENSE`. `player/heaac/wasm/aac.wasm` contains FFmpeg's AAC decoder and libavutil alone; those FFmpeg parts are LGPL-2.1-or-later. Their pinned source and exact rebuild steps are in `player/heaac/wasm/build.sh`, and the license text is in `player/heaac/wasm/LGPL-2.1.txt`. Neither FFmpeg build includes FFmpeg's GPL or nonfree parts.

