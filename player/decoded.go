package player

import (
	"errors"
	"io"
	"math"
	"sync"

	_ "github.com/egoist/mygo/audio/aac" // AAC in MP4
	"github.com/egoist/mygo/audio/mp4"

	"github.com/AMDL-Web/amcore-go/player/audio"
	_ "github.com/AMDL-Web/amcore-go/player/heaac" // HE-AAC in MP4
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
	dl  *Download
	pos int64
}

func (f *downloadFile) ReadAt(b []byte, off int64) (int, error) {
	f.dl.waitFor(off + int64(len(b)))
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
	pos  int64 // the frame Read returns next
	ch   int
	spec *Spectrum
	drop func() // lets the download go, as the stream closes
	once sync.Once
}

// openDecoded opens dl with open, one of MyGo's decoders, which must decode to
// mono or stereo. Its spectrum is measured only where measure asks for it.
func openDecoded(dl *Download, open func(io.ReadSeeker) (audio.Decoder, error), measure bool) (*DecodedStream, error) {
	d, err := open(&downloadFile{dl: dl})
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
	return &DecodedStream{Decoder: d, dl: dl, ch: d.Channels(), spec: spec, drop: dl.Close}, nil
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
