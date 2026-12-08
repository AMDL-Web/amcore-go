// Package mp4 provides pure-Go ISO BMFF / fragmented MP4 utilities shared by
// Apple Music streaming and archival clients:
//
//   - Init segment preparation and encryption stripping ([PrepareInit],
//     [InspectInitEncryption], [SkipPriming]).
//   - Unified streaming fragment-by-fragment decryption supporting both
//     FairPlay CBCS and Widevine CENC (AES-128-CTR with subsamples) in either
//     passthrough or low-latency re-fragmented streaming modes ([DecryptStream]).
//   - Decrypted sample plausibility checks for ALAC and AAC ([PlausibleALAC],
//     [PlausibleAAC], [PlausibilityChecker]) to detect bad/stale keys before
//     emitting noise.
//   - ISO/IEC 14496-12 loudness (moov/trak/udta/ludt: tlou & alou) parsing and
//     Apple Sound Check gain calculation ([ReadLoudness], [Loudness]).
//   - Pure-Go ALAC packet inspection, escape-frame tail validation, terminator
//     repair, and opt-in two-sided AR24 single-sample error concealment
//     ([InspectALACPacket], [PatchALACPacketTerminator], [ConcealALACEscapePacket],
//     [RepairALAC], [RepairALACWithOptions], [RepairALACTerminators]) plus MP4
//     box/sample/ALAC layout verification ([VerifyMP4Layout], [ScanALACPackets])
//     without external subprocesses.
package mp4
