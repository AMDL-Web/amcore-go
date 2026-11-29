// Package motionvideo decodes, fetches, and caches Apple Music animated cover
// videos (H.264 in fragmented MP4) without cgo or any UI framework dependency.
//
// On macOS, Play and PlayFile prefer Apple's AVFoundation hardware decoder
// loaded dynamically via purego (with Accelerate BGRA->RGBA channel swizzling),
// falling back to an embedded libavcodec H.264 decoder compiled to WebAssembly
// (wasm/h264.wasm) and executed via wazero on all amd64/arm64 platforms.
//
// UI frameworks with a custom video-decoder interface (such as mygo/ui) can
// wrap Decoder with a minimal adapter:
//
//	type uiAdapter struct{ motionvideo.Decoder }
//	func (a uiAdapter) Next() (ui.VideoFrame, error) {
//		f, err := a.Decoder.Next()
//		return ui.VideoFrame{Image: f.Image, Duration: f.Duration}, err
//	}
package motionvideo

import (
	"errors"
	"image"
	"time"
)

var (
	// ErrUnsupported is returned when the requested decoding backend is not
	// available on the current OS/architecture.
	ErrUnsupported = errors.New("motionvideo: decoder backend not supported on this platform")
	// ErrClosed is returned when Next or Rewind is called after Close.
	ErrClosed = errors.New("motionvideo: decoder is closed")
	// ErrNotFragmented is returned when input data is not a fragmented MP4 with an init segment.
	ErrNotFragmented = errors.New("motionvideo: not a fragmented MP4")
	// ErrNoH264Track is returned when the MP4 contains no H.264 (avc1/avc3) video track.
	ErrNoH264Track = errors.New("motionvideo: no H.264 track")
	// ErrNoFrames is returned when the H.264 track contains zero video samples.
	ErrNoFrames = errors.New("motionvideo: no video frames")
	// ErrNoVariant is returned when an HLS master playlist has no matching H.264 variant.
	ErrNoVariant = errors.New("motionvideo: no matching H.264 variant")
	// ErrFileTooLarge is returned when an animated-cover download exceeds maxBytes.
	ErrFileTooLarge = errors.New("motionvideo: file exceeds maximum allowed size")
)

// Frame is one decoded video frame and its display duration.
// Image may share backing memory across consecutive Next calls on the same
// Decoder; callers that keep pixels past the next call must copy Image.Pix.
type Frame struct {
	Image    *image.RGBA
	Duration time.Duration
}

// Decoder decodes a looping animated-cover MP4 stream frame by frame.
// Next returns io.EOF after the final frame; Rewind resets to before the first
// frame. A Decoder must be called from one goroutine at a time.
type Decoder interface {
	Next() (Frame, error)
	Rewind() error
	Close() error
}
