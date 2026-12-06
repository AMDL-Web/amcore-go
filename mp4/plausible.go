package mp4

import "strings"

// DefaultPlausibleSampleCount is the number of encrypted-length samples
// checked the first time a key is used.
const DefaultPlausibleSampleCount = 8

// MinEncryptedSampleLen is the minimum sample length subject to AES-block
// encryption; shorter samples are skipped by [PlausibleSamples].
const MinEncryptedSampleLen = 16

// PlausibleALAC reports whether sample starts like a valid ALAC packet: a
// single-channel element (0) or channel-pair element (1), instance 0, followed
// by twelve zero unused bits. Random noise from a wrong key matches roughly
// once in 130,000 samples.
func PlausibleALAC(sample []byte) bool {
	if len(sample) < 3 {
		return false
	}
	element := sample[0] >> 5
	instance := (sample[0] >> 1) & 0xF
	unused := uint16(sample[0]&1)<<11 | uint16(sample[1])<<3 | uint16(sample[2]>>5)
	return (element == 0 || element == 1) && instance == 0 && unused == 0
}

// PlausibleAAC reports whether sample starts like a valid AAC (including
// HE-AAC) raw data block: a single-channel element (0) or channel-pair element
// (1) with instance 0. Random noise matches once in 64 samples, so checking
// [DefaultPlausibleSampleCount] samples yields a < 2^-48 false-positive rate.
func PlausibleAAC(sample []byte) bool {
	if len(sample) < 1 {
		return false
	}
	element := sample[0] >> 5
	instance := (sample[0] >> 1) & 0xF
	return (element == 0 || element == 1) && instance == 0
}

// PlausibleSamples adapts a single-sample predicate into a batch plausibility
// checker suitable for [StreamOptions.Check]. Up to [DefaultPlausibleSampleCount]
// samples of length >= [MinEncryptedSampleLen] are tested.
func PlausibleSamples(predicate func([]byte) bool) func([][]byte) bool {
	if predicate == nil {
		return nil
	}
	return func(samples [][]byte) bool {
		checked := 0
		for _, s := range samples {
			if checked == DefaultPlausibleSampleCount {
				break
			}
			if len(s) < MinEncryptedSampleLen {
				continue
			}
			if !predicate(s) {
				return false
			}
			checked++
		}
		return true
	}
}

// PlausiblePrefixEnd returns the smallest prefix length of samples containing
// up to [DefaultPlausibleSampleCount] samples of length >=
// [MinEncryptedSampleLen], matching the exact prefix inspected by
// [PlausibleSamples].
func PlausiblePrefixEnd(samples [][]byte) int {
	checked := 0
	for i, s := range samples {
		if len(s) < MinEncryptedSampleLen {
			continue
		}
		checked++
		if checked == DefaultPlausibleSampleCount {
			return i + 1
		}
	}
	return len(samples)
}

// PlausibilityChecker returns a batch plausibility checker for codec ("alac",
// "aac", "mp4a", "aac-lc", "aac-he"), or nil when no plausibility heuristic
// applies (for example Dolby Atmos "ec-3").
func PlausibilityChecker(codec string) func([][]byte) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "alac":
		return PlausibleSamples(PlausibleALAC)
	case "aac", "mp4a", "aac-lc", "aac-he", "he-aac":
		return PlausibleSamples(PlausibleAAC)
	default:
		return nil
	}
}
