package motionvideo

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

//go:embed wasm/h264.wasm
var h264Wasm []byte

// Supported reports whether this machine can run the embedded WebAssembly H.264
// decoder at native speed. wazero compiles WebAssembly to machine code on amd64
// and arm64 only; interpreting it on other architectures is too slow for video.
func Supported() bool { return runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" }

var engine struct {
	mu       sync.Mutex
	once     sync.Once
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	err      error
	cacheDir string
}

// SetCacheDir configures the directory used to persist wazero's compiled
// machine code for h264.wasm so subsequent app launches skip recompilation.
// Call before the first WASM decoder opens.
func SetCacheDir(dir string) {
	engine.mu.Lock()
	engine.cacheDir = dir
	engine.mu.Unlock()
}

// load compiles h264.wasm once on first WASM decoder open.
func load() (wazero.Runtime, wazero.CompiledModule, error) {
	engine.once.Do(func() {
		if !Supported() {
			engine.err = fmt.Errorf("%w: no wazero compiler for %s", ErrUnsupported, runtime.GOARCH)
			return
		}
		engine.mu.Lock()
		cacheDir := engine.cacheDir
		engine.mu.Unlock()

		ctx := context.Background()
		cfg := wazero.NewRuntimeConfigCompiler()
		if cacheDir != "" {
			if c, err := wazero.NewCompilationCacheWithDir(cacheDir); err == nil {
				cfg = cfg.WithCompilationCache(c)
			}
		}
		rt := wazero.NewRuntimeWithConfig(ctx, cfg)
		if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
			_ = rt.Close(ctx)
			engine.err = err
			return
		}
		compiled, err := rt.CompileModule(ctx, h264Wasm)
		if err != nil {
			_ = rt.Close(ctx)
			engine.err = err
			return
		}
		engine.rt, engine.compiled = rt, compiled
	})
	return engine.rt, engine.compiled, engine.err
}

// WasmDecoder decodes a fragmented MP4 of H.264 using the embedded libavcodec
// WebAssembly module via wazero. Each instance owns an isolated WebAssembly
// linear memory and must be used from one goroutine at a time.
type WasmDecoder struct {
	mod api.Module
	mem api.Memory
	fn  struct{ malloc, send, receive, flush, rgba, close api.Function }
	ctx context.Context
	dec uint64
	// buf is a reusable scratch buffer in module memory of capacity room bytes;
	// out points to two uint32 slots where h264_rgba writes width and height.
	buf, room, out uint32

	samples  []mp4.FullSample
	next     int
	draining bool
	frame    time.Duration
	img      image.RGBA
}

var _ Decoder = (*WasmDecoder)(nil)

// Play opens a fragmented H.264 MP4 from memory. On macOS it uses AVFoundation
// hardware decoding when available, falling back to Open (wazero WASM).
func Play(data []byte) (Decoder, error) {
	if Hardware() {
		if d, err := openHardware(data); err == nil {
			return d, nil
		}
	}
	return Open(data)
}

// PlayFile opens an MP4 file on disk. On macOS it passes the file directly to
// AVFoundation without making a temporary copy (Close does not delete path);
// elsewhere, or if hardware decoding fails, it reads the file and falls back to
// Open (wazero WASM).
func PlayFile(path string) (Decoder, error) {
	if Hardware() {
		if d, err := openHardwareFile(path); err == nil {
			return d, nil
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Open(data)
}

// Open creates a WebAssembly-backed decoder for a fragmented H.264 MP4.
// data must not be mutated while the decoder is open.
func Open(data []byte) (*WasmDecoder, error) {
	samples, avcC, frame, err := demux(data)
	if err != nil {
		return nil, err
	}
	rt, compiled, err := load()
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize"))
	if err != nil {
		return nil, err
	}
	d := &WasmDecoder{mod: mod, mem: mod.Memory(), ctx: ctx, samples: samples, frame: frame}
	d.fn.malloc = mod.ExportedFunction("h264_malloc")
	d.fn.send = mod.ExportedFunction("h264_send")
	d.fn.receive = mod.ExportedFunction("h264_receive")
	d.fn.flush = mod.ExportedFunction("h264_flush")
	d.fn.rgba = mod.ExportedFunction("h264_rgba")
	d.fn.close = mod.ExportedFunction("h264_close")
	fail := func(err error) (*WasmDecoder, error) {
		_ = mod.Close(ctx)
		return nil, err
	}
	if d.out, err = d.alloc(8); err != nil {
		return fail(err)
	}
	p, err := d.put(avcC)
	if err != nil {
		return fail(err)
	}
	r, err := mod.ExportedFunction("h264_open").Call(ctx, uint64(p), uint64(len(avcC)))
	if err != nil {
		return fail(err)
	}
	if r[0] == 0 {
		return fail(errors.New("motionvideo: decoder rejected stream configuration"))
	}
	d.dec = r[0]
	return d, nil
}

func (d *WasmDecoder) alloc(n int) (uint32, error) {
	r, err := d.fn.malloc.Call(d.ctx, uint64(n))
	if err != nil {
		return 0, err
	}
	if r[0] == 0 {
		return 0, errors.New("motionvideo: wasm out of memory")
	}
	return uint32(r[0]), nil
}

// put copies b into module memory at buf, growing buf as needed.
func (d *WasmDecoder) put(b []byte) (uint32, error) {
	if uint32(len(b)) > d.room {
		n := max(len(b), 64<<10)
		p, err := d.alloc(n)
		if err != nil {
			return 0, err
		}
		d.buf, d.room = p, uint32(n)
	}
	if !d.mem.Write(d.buf, b) {
		return 0, errors.New("motionvideo: sample write out of wasm memory bounds")
	}
	return d.buf, nil
}

// Next decodes the next frame, returning io.EOF after the last frame.
// Frame.Image references the module's memory and remains valid until the next
// call to Next, Rewind, or Close.
func (d *WasmDecoder) Next() (Frame, error) {
	if d.mod == nil {
		return Frame{}, ErrClosed
	}
	for {
		r, err := d.fn.receive.Call(d.ctx, d.dec)
		if err != nil {
			return Frame{}, err
		}
		switch int32(r[0]) {
		case 1:
			return d.picture()
		case 2:
			return Frame{}, io.EOF
		case 0:
		default:
			return Frame{}, fmt.Errorf("motionvideo: decoding failed (%d)", int32(r[0]))
		}
		if d.next >= len(d.samples) {
			if d.draining {
				return Frame{}, io.EOF
			}
			// Drain buffered B-frames by sending an empty flush packet.
			d.draining = true
			if _, err := d.fn.send.Call(d.ctx, d.dec, 0, 0); err != nil {
				return Frame{}, err
			}
			continue
		}
		s := d.samples[d.next].Data
		d.next++
		p, err := d.put(s)
		if err != nil {
			return Frame{}, err
		}
		r, err = d.fn.send.Call(d.ctx, d.dec, uint64(p), uint64(len(s)))
		if err != nil {
			return Frame{}, err
		}
		if int32(r[0]) < 0 {
			return Frame{}, fmt.Errorf("motionvideo: sample decode failed (%d)", int32(r[0]))
		}
	}
}

func (d *WasmDecoder) picture() (Frame, error) {
	r, err := d.fn.rgba.Call(d.ctx, d.dec, uint64(d.out))
	if err != nil {
		return Frame{}, err
	}
	if r[0] == 0 {
		return Frame{}, errors.New("motionvideo: unsupported pixel format (expected 8-bit 4:2:0)")
	}
	w, _ := d.mem.ReadUint32Le(d.out)
	h, _ := d.mem.ReadUint32Le(d.out + 4)
	pix, ok := d.mem.Read(uint32(r[0]), w*h*4)
	if !ok {
		return Frame{}, errors.New("motionvideo: decoded frame out of wasm memory bounds")
	}
	d.img = image.RGBA{Pix: pix, Stride: int(w) * 4, Rect: image.Rect(0, 0, int(w), int(h))}
	return Frame{Image: &d.img, Duration: d.frame}, nil
}

// Rewind resets the decoder back to before the first frame.
func (d *WasmDecoder) Rewind() error {
	if d.mod == nil {
		return ErrClosed
	}
	if _, err := d.fn.flush.Call(d.ctx, d.dec); err != nil {
		return err
	}
	d.next, d.draining = 0, false
	return nil
}

// Close releases the WebAssembly decoder and its linear memory. Close is idempotent.
func (d *WasmDecoder) Close() error {
	if d.mod == nil {
		return nil
	}
	_, _ = d.fn.close.Call(d.ctx, d.dec)
	err := d.mod.Close(d.ctx)
	d.mod = nil
	d.dec = 0
	return err
}

// Size reads the H.264 video frame dimensions from the MP4 header without
// decoding any frames.
func Size(data []byte) (w, h int, err error) {
	f, err := mp4.DecodeFile(bytes.NewReader(data))
	if err != nil {
		return 0, 0, err
	}
	v, err := videoTrack(f)
	if err != nil {
		return 0, 0, err
	}
	avc := v.Mdia.Minf.Stbl.Stsd.AvcX
	return int(avc.Width), int(avc.Height), nil
}

func videoTrack(f *mp4.File) (*mp4.TrakBox, error) {
	if f.Init == nil || f.Init.Moov == nil {
		return nil, ErrNotFragmented
	}
	for _, t := range f.Init.Moov.Traks {
		if t.Mdia == nil || t.Mdia.Minf == nil || t.Mdia.Minf.Stbl == nil {
			continue
		}
		if stsd := t.Mdia.Minf.Stbl.Stsd; stsd != nil && stsd.AvcX != nil && stsd.AvcX.AvcC != nil {
			return t, nil
		}
	}
	return nil, ErrNoH264Track
}

// demux extracts the H.264 track's samples in decoding order, its raw avcC
// decoder configuration record, and the average frame duration.
func demux(data []byte) ([]mp4.FullSample, []byte, time.Duration, error) {
	f, err := mp4.DecodeFile(bytes.NewReader(data))
	if err != nil {
		return nil, nil, 0, err
	}
	trak, err := videoTrack(f)
	if err != nil {
		return nil, nil, 0, err
	}
	id := trak.Tkhd.TrackID
	var trex *mp4.TrexBox
	if mvex := f.Init.Moov.Mvex; mvex != nil {
		for _, t := range mvex.Trexs {
			if t.TrackID == id {
				trex = t
			}
		}
	}
	var samples []mp4.FullSample
	var total uint64
	for _, seg := range f.Segments {
		for _, frag := range seg.Fragments {
			if frag.Moof == nil || frag.Moof.Traf == nil || frag.Moof.Traf.Tfhd == nil || frag.Moof.Traf.Tfhd.TrackID != id {
				continue
			}
			s, err := frag.GetFullSamples(trex)
			if err != nil {
				return nil, nil, 0, err
			}
			for _, x := range s {
				total += uint64(x.Dur)
			}
			samples = append(samples, s...)
		}
	}
	if len(samples) == 0 {
		return nil, nil, 0, ErrNoFrames
	}
	var avcC bytes.Buffer
	if err := trak.Mdia.Minf.Stbl.Stsd.AvcX.AvcC.Encode(&avcC); err != nil {
		return nil, nil, 0, err
	}
	avcBytes := avcC.Bytes()
	if len(avcBytes) <= 8 {
		return nil, nil, 0, errors.New("motionvideo: truncated avcC box")
	}
	scale := uint64(0)
	if trak.Mdia.Mdhd != nil {
		scale = uint64(trak.Mdia.Mdhd.Timescale)
	}
	frame := time.Second / 30
	if scale > 0 && total > 0 {
		frame = time.Duration(total * uint64(time.Second) / scale / uint64(len(samples)))
	}
	return samples, avcBytes[8:], frame, nil
}
