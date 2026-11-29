//go:build darwin

package motionvideo

import (
	"errors"
	"image"
	"io"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// On macOS, animated covers are decoded with AVFoundation hardware video
// decoding reached dynamically via purego (zero cgo). When opening from in-memory
// bytes, a temporary file is written for AVURLAsset and deleted in Close; when
// opening an existing on-disk path via PlayFile, the file is read in place and
// left intact on Close.

// coreMedia holds the CoreMedia, CoreVideo, CoreFoundation, and optional
// Accelerate C entry points resolved via purego; nil when frameworks failed to load.
type coreMedia struct {
	imageBuffer func(sample uintptr) uintptr
	lock        func(buf uintptr, flags uint64) int32
	unlock      func(buf uintptr, flags uint64) int32
	base        func(buf uintptr) unsafe.Pointer
	rowBytes    func(buf uintptr) uintptr
	width       func(buf uintptr) uintptr
	height      func(buf uintptr) uintptr
	release     func(ref uintptr)
	// permute is Accelerate's vImagePermuteChannels_ARGB8888, performing SIMD
	// BGRA->RGBA channel swizzling; nil if Accelerate did not load.
	permute func(src, dst *vImageBuffer, order *[4]uint8, flags uint32) int
}

// vImageBuffer matches Accelerate's vImage_Buffer layout.
type vImageBuffer struct {
	data          unsafe.Pointer
	height, width uintptr
	rowBytes      uintptr
}

var media = sync.OnceValue(func() *coreMedia {
	open := func(path string) uintptr {
		h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return 0
		}
		return h
	}
	if open("/System/Library/Frameworks/AVFoundation.framework/AVFoundation") == 0 {
		return nil
	}
	cm := open("/System/Library/Frameworks/CoreMedia.framework/CoreMedia")
	cv := open("/System/Library/Frameworks/CoreVideo.framework/CoreVideo")
	cf := open("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation")
	if cm == 0 || cv == 0 || cf == 0 {
		return nil
	}
	m := &coreMedia{}
	purego.RegisterLibFunc(&m.imageBuffer, cm, "CMSampleBufferGetImageBuffer")
	purego.RegisterLibFunc(&m.lock, cv, "CVPixelBufferLockBaseAddress")
	purego.RegisterLibFunc(&m.unlock, cv, "CVPixelBufferUnlockBaseAddress")
	purego.RegisterLibFunc(&m.base, cv, "CVPixelBufferGetBaseAddress")
	purego.RegisterLibFunc(&m.rowBytes, cv, "CVPixelBufferGetBytesPerRow")
	purego.RegisterLibFunc(&m.width, cv, "CVPixelBufferGetWidth")
	purego.RegisterLibFunc(&m.height, cv, "CVPixelBufferGetHeight")
	purego.RegisterLibFunc(&m.release, cf, "CFRelease")
	if acc := open("/System/Library/Frameworks/Accelerate.framework/Accelerate"); acc != 0 {
		purego.RegisterLibFunc(&m.permute, acc, "vImagePermuteChannels_ARGB8888")
	}
	return m
})

// Hardware reports whether AVFoundation hardware video decoding is available on
// this macOS machine.
func Hardware() bool { return media() != nil }

var (
	selAlloc   = objc.RegisterName("alloc")
	selInit    = objc.RegisterName("init")
	selRelease = objc.RegisterName("release")
	selRetain  = objc.RegisterName("retain")
	selDrain   = objc.RegisterName("drain")
)

// nsString returns an autoreleased NSString for s.
func nsString(s string) objc.ID {
	b := append([]byte(s), 0)
	return objc.ID(objc.GetClass("NSString")).Send(objc.RegisterName("stringWithUTF8String:"), &b[0])
}

// pooled executes fn on a locked OS thread inside a fresh NSAutoreleasePool.
func pooled(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(selAlloc).Send(selInit)
	defer pool.Send(selDrain)
	fn()
}

const (
	pixelBGRA    = 0x42475241 // kCVPixelFormatType_32BGRA ('BGRA')
	pixelKey     = "PixelFormatType"
	mediaVideo   = "vide"
	readerDone   = 2 // AVAssetReaderStatusCompleted
	lockReadOnly = 1 // kCVPixelBufferLock_ReadOnly
)

type hardware struct {
	m             *coreMedia
	path          string
	removeOnClose bool
	asset         objc.ID
	track         objc.ID
	settings      objc.ID
	reader        objc.ID
	output        objc.ID
	frame         time.Duration
	img           image.RGBA
}

var _ Decoder = (*hardware)(nil)

// openHardware writes data to a temporary .mp4 file and opens it with AVFoundation.
func openHardware(data []byte) (Decoder, error) {
	m := media()
	if m == nil {
		return nil, ErrUnsupported
	}
	f, err := os.CreateTemp("", "amcore-motion-*.mp4")
	if err != nil {
		return nil, err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return nil, err
	}
	return newHardware(m, f.Name(), true)
}

// openHardwareFile opens an existing .mp4 file path directly with AVFoundation.
func openHardwareFile(path string) (Decoder, error) {
	m := media()
	if m == nil {
		return nil, ErrUnsupported
	}
	return newHardware(m, path, false)
}

func newHardware(m *coreMedia, path string, removeOnClose bool) (Decoder, error) {
	h := &hardware{m: m, path: path, removeOnClose: removeOnClose, frame: time.Second / 30}
	var err error
	pooled(func() { err = h.open() })
	if err != nil {
		_ = h.Close()
		return nil, err
	}
	return h, nil
}

func (h *hardware) open() error {
	url := objc.ID(objc.GetClass("NSURL")).Send(objc.RegisterName("fileURLWithPath:"), nsString(h.path))
	h.asset = objc.ID(objc.GetClass("AVURLAsset")).Send(objc.RegisterName("URLAssetWithURL:options:"), url, objc.ID(0)).Send(selRetain)
	if h.asset == 0 {
		return errors.New("motionvideo: AVURLAsset returned nil")
	}
	tracks := h.asset.Send(objc.RegisterName("tracksWithMediaType:"), nsString(mediaVideo))
	if tracks == 0 || objc.Send[uint](tracks, objc.RegisterName("count")) == 0 {
		return errors.New("motionvideo: no video track")
	}
	h.track = tracks.Send(objc.RegisterName("objectAtIndex:"), uint(0)).Send(selRetain)
	if rate := objc.Send[float32](h.track, objc.RegisterName("nominalFrameRate")); rate > 0 {
		h.frame = time.Duration(float64(time.Second) / float64(rate))
	}
	format := objc.ID(objc.GetClass("NSNumber")).Send(objc.RegisterName("numberWithUnsignedInt:"), uint32(pixelBGRA))
	h.settings = objc.ID(objc.GetClass("NSDictionary")).Send(objc.RegisterName("dictionaryWithObject:forKey:"), format, nsString(pixelKey)).Send(selRetain)
	return h.start()
}

// start creates a fresh AVAssetReader positioned at the beginning of the asset.
func (h *hardware) start() error {
	h.stop()
	h.reader = objc.ID(objc.GetClass("AVAssetReader")).Send(selAlloc).Send(objc.RegisterName("initWithAsset:error:"), h.asset, objc.ID(0))
	if h.reader == 0 {
		return errors.New("motionvideo: AVAssetReader failed to initialize")
	}
	h.output = objc.ID(objc.GetClass("AVAssetReaderTrackOutput")).Send(selAlloc).
		Send(objc.RegisterName("initWithTrack:outputSettings:"), h.track, h.settings)
	if h.output == 0 {
		return errors.New("motionvideo: AVAssetReaderTrackOutput failed to initialize")
	}
	h.output.Send(objc.RegisterName("setAlwaysCopiesSampleData:"), false)
	h.reader.Send(objc.RegisterName("addOutput:"), h.output)
	if !objc.Send[bool](h.reader, objc.RegisterName("startReading")) {
		return errors.New("motionvideo: AVAssetReader failed to start reading")
	}
	return nil
}

func (h *hardware) stop() {
	if h.reader != 0 {
		h.reader.Send(objc.RegisterName("cancelReading"))
		h.reader.Send(selRelease)
		h.reader = 0
	}
	if h.output != 0 {
		h.output.Send(selRelease)
		h.output = 0
	}
}

// Next decodes the next frame, returning io.EOF after the last frame.
// Frame.Image is reused across calls and must be copied if retained.
func (h *hardware) Next() (f Frame, err error) {
	if h.asset == 0 || h.output == 0 {
		return Frame{}, ErrClosed
	}
	pooled(func() { f, err = h.next() })
	return f, err
}

func (h *hardware) next() (Frame, error) {
	for {
		sample := uintptr(h.output.Send(objc.RegisterName("copyNextSampleBuffer")))
		if sample == 0 {
			if objc.Send[int](h.reader, objc.RegisterName("status")) == readerDone {
				return Frame{}, io.EOF
			}
			return Frame{}, errors.New("motionvideo: AVFoundation failed to decode: " + h.readerError())
		}
		buf := h.m.imageBuffer(sample)
		if buf == 0 {
			h.m.release(sample)
			continue
		}
		err := h.copyOut(buf)
		h.m.release(sample)
		if err != nil {
			return Frame{}, err
		}
		return Frame{Image: &h.img, Duration: h.frame}, nil
	}
}

func (h *hardware) copyOut(buf uintptr) error {
	if h.m.lock(buf, lockReadOnly) != 0 {
		return errors.New("motionvideo: CVPixelBufferLockBaseAddress failed")
	}
	defer h.m.unlock(buf, lockReadOnly)
	w, ht, row := int(h.m.width(buf)), int(h.m.height(buf)), int(h.m.rowBytes(buf))
	if w <= 0 || ht <= 0 {
		return errors.New("motionvideo: empty pixel buffer")
	}
	if h.img.Rect.Dx() != w || h.img.Rect.Dy() != ht {
		h.img = *image.NewRGBA(image.Rect(0, 0, w, ht))
	}
	toRGBA(h.m.permute, &h.img, h.m.base(buf), row)
	return nil
}

// bgraToRGBA maps BGRA source channels to RGBA destination channels for Accelerate.
var bgraToRGBA = [4]uint8{2, 1, 0, 3}

// toRGBA copies a BGRA pixel buffer into img as RGBA, using Accelerate SIMD
// when permute is non-nil and falling back to a pure-Go uint32 swap loop.
func toRGBA(permute func(src, dst *vImageBuffer, order *[4]uint8, flags uint32) int, img *image.RGBA, base unsafe.Pointer, row int) {
	w, ht := img.Rect.Dx(), img.Rect.Dy()
	if w <= 0 || ht <= 0 {
		return
	}
	if permute != nil {
		src := vImageBuffer{data: base, height: uintptr(ht), width: uintptr(w), rowBytes: uintptr(row)}
		dst := vImageBuffer{data: unsafe.Pointer(&img.Pix[0]), height: uintptr(ht), width: uintptr(w), rowBytes: uintptr(img.Stride)}
		if permute(&src, &dst, &bgraToRGBA, 0) == 0 {
			return
		}
	}
	for y := range ht {
		src := unsafe.Slice((*uint32)(unsafe.Add(base, y*row)), w)
		dst := unsafe.Slice((*uint32)(unsafe.Pointer(&img.Pix[y*img.Stride])), w)
		for x, v := range src {
			dst[x] = v&0xff00ff00 | v>>16&0xff | v&0xff<<16
		}
	}
}

func (h *hardware) readerError() string {
	e := h.reader.Send(objc.RegisterName("error"))
	if e == 0 {
		return "no error given"
	}
	return goString(e.Send(objc.RegisterName("description")))
}

func goString(s objc.ID) string {
	if s == 0 {
		return ""
	}
	p := objc.Send[*byte](s, objc.RegisterName("UTF8String"))
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

// Rewind resets AVFoundation playback back to the first frame.
func (h *hardware) Rewind() (err error) {
	if h.asset == 0 {
		return ErrClosed
	}
	pooled(func() { err = h.start() })
	return err
}

// Close releases AVFoundation resources and deletes any temporary file created
// by Play. Close is idempotent.
func (h *hardware) Close() error {
	pooled(func() {
		h.stop()
		for _, id := range []*objc.ID{&h.settings, &h.track, &h.asset} {
			if *id != 0 {
				id.Send(selRelease)
				*id = 0
			}
		}
	})
	if h.removeOnClose && h.path != "" {
		p := h.path
		h.path = ""
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
