package player

import (
	"errors"
	"io"
	"math"
	"sync"
	"time"

	_ "github.com/egoist/mygo/audio/aac" // AAC in MP4
	"github.com/egoist/mygo/audio/mp4"

	"github.com/AMDL-Web/amcore-go/player/audio"
	_ "github.com/AMDL-Web/amcore-go/player/heaac" // HE-AAC in MP4
)

// Rebuffer hysteresis after starvation: once a read stalls for at least
// StarvedAfter while a download is still running, wait for rebufferDuration of
// compressed audio ahead of the read point (clamped to [rebufferMinBytes,
// rebufferMaxBytes], bounded by rebufferMaxWait) before resuming decode.
var (
	rebufferDuration = 4 * time.Second
	rebufferMinBytes = int64(128 << 10)
	rebufferMaxBytes = int64(4 << 20)
	rebufferMaxWait  = 6 * time.Second
)

// Stream is a decoded downloadable stream. Source returns the download decoded
// and its spectrum, for progress display and visualizers.
type Stream interface {
	audio.Decoder
	Close() error
	Source() (*Download, *Spectrum)
}

// downloadFile reads a download as a file, for MyGo's decoders: what's asked
// of it that isn't in yet, it waits for. A download whose size isn't known
// says it is as big as can be, so that nothing waits for all of it to come in
// just to know.
type downloadFile struct {
	dl          *Download
	pos         int64
	rebufferBPS int64 // fallback bytes/sec once opened; 0 disables rebuffer during init
	now         func() time.Time
	isStarved   func() bool
	observedBPS func(readOff int64) int64
}

func (f *downloadFile) rebufferAhead(readOff int64) int64 {
	if f.rebufferBPS <= 0 || rebufferDuration <= 0 {
		return 0
	}
	bps := f.rebufferBPS
	if f.observedBPS != nil {
		if obs := f.observedBPS(readOff); obs > 0 {
			bps = obs
		}
	}
	ahead := int64(float64(bps) * rebufferDuration.Seconds())
	return min(max(ahead, rebufferMinBytes), rebufferMaxBytes)
}

func (f *downloadFile) waitNeed(need int64) {
	f.dl.mu.Lock()
	ready := f.dl.n >= need || f.dl.done
	f.dl.mu.Unlock()
	if ready {
		return
	}

	now := f.now
	if now == nil {
		now = time.Now
	}
	start := now()
	f.dl.waitFor(need)

	ahead := f.rebufferAhead(need)
	if ahead <= 0 {
		return
	}
	starvedNow := now().Sub(start) >= StarvedAfter || (f.isStarved != nil && f.isStarved())
	if !starvedNow {
		return
	}
	f.dl.waitForUntil(need+ahead, rebufferMaxWait)
}

func (f *downloadFile) ReadAt(b []byte, off int64) (int, error) {
	f.waitNeed(off + int64(len(b)))
	f.dl.mu.Lock()
	defer f.dl.mu.Unlock()
	n, err := f.dl.readAt(b, off)
	if n < len(b) && err == nil {
		err = f.dl.err
		if err == nil {
			err = io.ErrUnexpectedEOF // cut short
		}
	}
	return n, err
}

func (f *downloadFile) Read(b []byte) (int, error) {
	if len(b) > 0 {
		f.waitNeed(f.pos + 1)
	}
	r := downloadReader{d: f.dl, pos: f.pos}
	n, err := r.Read(b)
	f.pos = r.pos
	return n, err
}

func (f *downloadFile) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += f.pos
	case io.SeekEnd:
		f.dl.mu.Lock()
		size := f.dl.size
		if f.dl.done {
			size = f.dl.n
		}
		f.dl.mu.Unlock()
		if size <= 0 {
			size = math.MaxInt64
		}
		off += size
	}
	if off < 0 {
		return 0, errors.New("player: seek before the start")
	}
	f.pos = off
	return off, nil
}

// DecodedStream decodes a download with MyGo's MP4 decoder, and measures the
// spectrum of what it decodes, for visualizers.
type DecodedStream struct {
	audio.Decoder
	dl   *Download
	file *downloadFile
	pos  int64 // the frame Read returns next
	ch   int
	spec *Spectrum
	drop func() // lets the download go, as the stream closes
	once sync.Once
}

func defaultRebufferBPS(sampleRate int) int64 {
	switch {
	case sampleRate >= 176400:
		return 768 << 10 // ~6 Mbps (192/24 ALAC)
	case sampleRate >= 88200:
		return 384 << 10 // ~3 Mbps (96/24 ALAC)
	default:
		return 128 << 10 // ~1 Mbps (44.1/48 ALAC)
	}
}

// openDecoded opens dl with open, one of MyGo's decoders, which must decode to
// mono or stereo. Its spectrum is measured only where measure asks for it.
func openDecoded(dl *Download, open func(io.ReadSeeker) (audio.Decoder, error), measure bool) (*DecodedStream, error) {
	f := &downloadFile{dl: dl}
	d, err := open(f)
	if err != nil {
		return nil, err
	}
	if ch := d.Channels(); ch < 1 || ch > 2 {
		return nil, errors.New("player: unsupported channel count")
	}
	var spec *Spectrum
	if measure {
		spec = newSpectrum(d.SampleRate())
	}
	s := &DecodedStream{Decoder: d, dl: dl, file: f, ch: d.Channels(), spec: spec, drop: dl.Close}
	f.rebufferBPS = defaultRebufferBPS(d.SampleRate())
	f.observedBPS = func(readOff int64) int64 {
		rate := d.SampleRate()
		if rate <= 0 || readOff <= 0 || s.pos < int64(rate*2) {
			return 0
		}
		return int64(float64(readOff) / (float64(s.pos) / float64(rate)))
	}
	return s, nil
}

func (s *DecodedStream) setRebufferBitRate(bitRate int) {
	if s.file != nil && bitRate > 0 {
		s.file.rebufferBPS = int64(bitRate / 8)
	}
}

func (s *DecodedStream) setStarved(fn func() bool) {
	if s.file != nil {
		s.file.isStarved = fn
	}
}

// openMP4Stream opens an .m4a as OpenMP4Stream does, measuring its spectrum
// only where measure asks for it.
func openMP4Stream(dl *Download, measure bool) (*DecodedStream, error) {
	return openDecoded(dl, func(r io.ReadSeeker) (audio.Decoder, error) { return mp4.NewDecoder(r) }, measure)
}

// OpenMP4Stream opens an .m4a, of ALAC or AAC, HE-AAC among it, measuring the
// spectrum of what it decodes. One cut into fragments, as a stream for DASH
// is, plays as its fragments come, its length from its index.
func OpenMP4Stream(dl *Download) (*DecodedStream, error) {
	return openMP4Stream(dl, true)
}

func (s *DecodedStream) Read(dst []float32) (int, error) {
	n, err := s.Decoder.Read(dst)
	if s.ch == 1 {
		stereo := make([]float32, n*2)
		for i, v := range dst[:n] {
			stereo[2*i], stereo[2*i+1] = v, v
		}
		s.spec.feed(s.pos, stereo)
	} else {
		s.spec.feed(s.pos, dst[:n])
	}
	s.pos += int64(n / s.ch)
	return n, err
}

func (s *DecodedStream) SetPosition(frame int64) error {
	s.pos = max(frame, 0)
	if n := s.Len(); n >= 0 {
		s.pos = min(s.pos, n)
	}
	return s.Decoder.SetPosition(frame)
}

func (s *DecodedStream) Close() error {
	s.once.Do(s.drop)
	return nil
}

// Source returns the download decoded, and its spectrum.
func (s *DecodedStream) Source() (*Download, *Spectrum) { return s.dl, s.spec }
