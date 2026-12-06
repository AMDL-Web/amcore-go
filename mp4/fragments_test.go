package mp4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"sync"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

func buildFairPlayTestFMP4(t *testing.T, ct []byte, frags, samplesPerFrag int) []byte {
	t.Helper()
	init := mp4ff.CreateEmptyInit()
	trak := init.AddEmptyTrack(44100, "audio", "und")
	kid := make([]byte, 16)
	constIV := make([]byte, 16)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(makeEncryptedAudioEntry("alac", "cbcs", kid, 0, constIV, 1, 0))

	var encBuf bytes.Buffer
	if err := init.Encode(&encBuf); err != nil {
		t.Fatal(err)
	}
	var decodeTime uint64
	for f := range frags {
		frag, err := mp4ff.CreateFragment(uint32(f+1), trak.Tkhd.TrackID)
		if err != nil {
			t.Fatal(err)
		}
		frag.Moof.AddChild(makeTestPSSH())
		for i := range samplesPerFrag {
			frag.AddFullSample(mp4ff.FullSample{
				Sample:     mp4ff.NewSample(mp4ff.SyncSampleFlags, 4096, uint32(len(ct)), int32(i%3)),
				DecodeTime: decodeTime,
				Data:       bytes.Clone(ct),
			})
			decodeTime += 4096
		}
		if err := frag.Encode(&encBuf); err != nil {
			t.Fatal(err)
		}
	}
	return encBuf.Bytes()
}

func TestDecryptFragmentsDirectFairPlayParity(t *testing.T) {
	tmpl, ct, pt := loadFairPlayGolden(t)
	fpDec, err := NewFairPlayDecrypter(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	raw := buildFairPlayTestFMP4(t, ct, 3, 20)
	keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return fpDec, nil }

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var gotInit bool
			var fragIndices []int
			var decryptFroms []int
			var progress []uint64
			err := DecryptFragments(context.Background(), bytes.NewReader(raw), keyOf, FragmentOptions{
				OnInit: func(init *mp4ff.InitSegment, enc InitEncryption) (InitDecision, error) {
					gotInit = init != nil && init.Moov != nil && enc.Codec == "alac" && enc.Scheme == "cbcs"
					return InitDecision{Check: PlausibilityChecker("alac")}, nil
				},
				OnFragment: func(_ context.Context, frag *FragmentInput) error {
					fragIndices = append(fragIndices, frag.Index)
					decryptFroms = append(decryptFroms, frag.DecryptFrom)
					if !frag.Encrypted || frag.Decrypter == nil || !frag.Contiguous {
						return errors.New("unexpected fragment encryption/contiguity flags")
					}
					if len(frag.Samples) != 20 || len(frag.Metas) != 20 {
						return errors.New("unexpected sample or meta count")
					}
					// Prefix [0:DecryptFrom) must already equal plaintext.
					for i := 0; i < frag.DecryptFrom; i++ {
						if !bytes.Equal(frag.Samples[i], pt) {
							return errors.New("prefix sample mismatch before caller decrypt")
						}
					}
					// Decrypt remaining samples in place.
					if frag.DecryptFrom < len(frag.Samples) {
						if err := DecryptSamples(frag.Decrypter, frag.Samples[frag.DecryptFrom:], nil, 2); err != nil {
							return err
						}
					}
					for i, s := range frag.Samples {
						if !bytes.Equal(s, pt) {
							return errors.New("decrypted sample mismatch")
						}
						if frag.Metas[i].Duration != 4096 || frag.Metas[i].CompositionTimeOffset != int32(i%3) {
							return errors.New("sample meta mismatch")
						}
					}
					if got := frag.MdatPayload[frag.ContigStart:frag.ContigEnd]; len(got) != frag.TotalSampleBytes {
						return errors.New("contiguous range length mismatch")
					}
					return nil
				},
				OnProgress: func(n uint64) { progress = append(progress, n) },
			})
			if err != nil {
				errs[id] = err
				return
			}
			if !gotInit || len(fragIndices) != 3 || len(progress) != 3 || progress[2] != uint64(len(raw)) {
				errs[id] = errors.New("unexpected init/fragment/progress accounting")
				return
			}
			if decryptFroms[0] != DefaultPlausibleSampleCount || decryptFroms[1] != 0 || decryptFroms[2] != 0 {
				errs[id] = errors.New("unexpected DecryptFrom progression across fragments")
				return
			}
		}(g)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d failed: %v", i, err)
		}
	}
}

func TestDecryptFragmentsPlausibilityRefreshAndFailure(t *testing.T) {
	tmpl, ct, pt := loadFairPlayGolden(t)
	goodDec, err := NewFairPlayDecrypter(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	badDec := SampleDecrypterFunc(func(sample []byte, _ SampleEncryption) error {
		for i := range sample {
			sample[i] ^= 0xFF
		}
		return nil
	})
	raw := buildFairPlayTestFMP4(t, ct, 1, 16)

	t.Run("refresh_succeeds", func(t *testing.T) {
		freshCalls := 0
		keyOf := func(_ int, fresh bool) (SampleDecrypter, error) {
			if fresh {
				freshCalls++
				return goodDec, nil
			}
			return badDec, nil
		}
		err := DecryptFragments(context.Background(), bytes.NewReader(raw), keyOf, FragmentOptions{
			OnInit: func(_ *mp4ff.InitSegment, _ InitEncryption) (InitDecision, error) {
				return InitDecision{Check: PlausibilityChecker("alac")}, nil
			},
			OnFragment: func(_ context.Context, frag *FragmentInput) error {
				if err := DecryptSamples(frag.Decrypter, frag.Samples[frag.DecryptFrom:], nil, 1); err != nil {
					return err
				}
				for i, s := range frag.Samples {
					if !bytes.Equal(s, pt) {
						t.Fatalf("sample %d mismatch after key refresh", i)
					}
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("DecryptFragments refresh = %v", err)
		}
		if freshCalls != 1 {
			t.Fatalf("fresh key calls = %d, want 1", freshCalls)
		}
	})

	t.Run("persistent_bad_key_fails", func(t *testing.T) {
		keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return badDec, nil }
		err := DecryptFragments(context.Background(), bytes.NewReader(raw), keyOf, FragmentOptions{
			OnInit: func(_ *mp4ff.InitSegment, _ InitEncryption) (InitDecision, error) {
				return InitDecision{Check: PlausibilityChecker("alac")}, nil
			},
			OnFragment: func(_ context.Context, _ *FragmentInput) error {
				t.Fatal("OnFragment must not be called after plausibility failure")
				return nil
			},
		})
		if !errors.Is(err, ErrPlausibilityFailed) {
			t.Fatalf("err = %v, want ErrPlausibilityFailed", err)
		}
	})
}

func TestDecryptFragmentsPassthroughSwitch(t *testing.T) {
	tmpl, ct, _ := loadFairPlayGolden(t)
	fpDec, err := NewFairPlayDecrypter(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	raw := buildFairPlayTestFMP4(t, ct, 2, 12)
	keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return fpDec, nil }

	var want bytes.Buffer
	if err := DecryptStream(context.Background(), bytes.NewReader(raw), &want, keyOf, StreamOptions{
		Mode:  OutputPassthrough,
		Check: PlausibilityChecker("alac"),
	}); err != nil {
		t.Fatalf("DecryptStream baseline = %v", err)
	}

	var got bytes.Buffer
	err = DecryptFragments(context.Background(), bytes.NewReader(raw), keyOf, FragmentOptions{
		OnInit: func(_ *mp4ff.InitSegment, _ InitEncryption) (InitDecision, error) {
			return InitDecision{Passthrough: &got, Check: PlausibilityChecker("alac")}, nil
		},
		OnFragment: func(_ context.Context, _ *FragmentInput) error {
			t.Fatal("OnFragment must not run when Passthrough is selected")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("DecryptFragments passthrough = %v", err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("passthrough bytes mismatch: got %d want %d", got.Len(), want.Len())
	}
}

func TestDecryptFragmentsLimitsAndErrors(t *testing.T) {
	tmpl, ct, _ := loadFairPlayGolden(t)
	fpDec, err := NewFairPlayDecrypter(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	raw := buildFairPlayTestFMP4(t, ct, 1, 10)
	keyOf := func(_ int, _ bool) (SampleDecrypter, error) { return fpDec, nil }

	t.Run("max_mdat_exceeded", func(t *testing.T) {
		err := DecryptFragments(context.Background(), bytes.NewReader(raw), keyOf, FragmentOptions{
			MaxMdatBytes: 1024,
			OnFragment:   func(context.Context, *FragmentInput) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Fatalf("err = %v, want exceeds limit", err)
		}
	})

	t.Run("trailing_moof_without_mdat", func(t *testing.T) {
		// Append a valid moof box (with no following mdat) after the complete stream.
		f, err := mp4ff.DecodeFile(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		var withDangling bytes.Buffer
		withDangling.Write(raw)
		if err := f.Segments[0].Fragments[0].Moof.Encode(&withDangling); err != nil {
			t.Fatal(err)
		}
		err = DecryptFragments(context.Background(), bytes.NewReader(withDangling.Bytes()), keyOf, FragmentOptions{
			OnFragment: func(context.Context, *FragmentInput) error { return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "mid-fragment") {
			t.Fatalf("err = %v, want mid-fragment error", err)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := DecryptFragments(ctx, bytes.NewReader(raw), keyOf, FragmentOptions{
			OnFragment: func(context.Context, *FragmentInput) error { return nil },
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("negative_trun_data_offset", func(t *testing.T) {
		// Construct a traf whose trun has a negative DataOffset making curAbs < 0.
		traf := &mp4ff.TrafBox{
			Tfhd: &mp4ff.TfhdBox{TrackID: 1, Flags: mp4ff.TfhdDefaultBaseIsMoofFlag},
		}
		trun := mp4ff.CreateTrun(0)
		trun.Flags |= mp4ff.TrunDataOffsetPresentFlag
		trun.DataOffset = -100
		trun.AddSample(mp4ff.NewSample(0, 1024, 16, 0))
		traf.Truns = []*mp4ff.TrunBox{trun}

		var mdat [32]byte
		binary.BigEndian.PutUint32(mdat[:4], 0)
		_, _, _, _, _, _, err := extractFragmentSamples(traf, nil, 10, 50, mdat[:], nil, nil)
		if err == nil || !strings.Contains(err.Error(), "precedes mdat payload") {
			t.Fatalf("err = %v, want precedes mdat payload", err)
		}
	})
}
