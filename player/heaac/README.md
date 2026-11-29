# player/heaac

High Efficiency audio. HE-AAC is AAC with spectral band replication (and parametric stereo), which MyGo's AAC decoder doesn't decode, so `wasm/aac.wasm` is FFmpeg's AAC decoder alone, built by `wasm/build.sh` and run with wazero. AAC-LC stays with MyGo's decoder.

The FFmpeg parts built into `aac.wasm` are under the LGPL 2.1 or later; `wasm/build.sh` downloads the pinned FFmpeg sources and rebuilds the exact embedded decoder. Nothing else of FFmpeg goes in: no demuxers (MyGo reads the MP4), no resampler, no threads.
