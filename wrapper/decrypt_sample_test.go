package wrapper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDecryptSampleCapabilityAndFallback(t *testing.T) {
	var keyCalls, decryptCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"ready":   true,
					"regions": []string{"us"},
					"capabilities": map[string]bool{
						"key":           false,
						"decryptSample": true,
					},
				},
			})
		case "/key":
			keyCalls.Add(1)
			http.NotFound(w, r)
		case "/decrypt-sample":
			decryptCalls.Add(1)
			var req struct {
				AdamID string `json:"adamId"`
				URI    string `json:"uri"`
				Sample string `json:"sample"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode /decrypt-sample request: %v", err)
			}
			if req.URI == PrefetchKeyURI && req.AdamID != PrefetchAdamID {
				t.Errorf("prefetch sample adamId = %q, want %q", req.AdamID, PrefetchAdamID)
			}
			raw, err := base64.StdEncoding.DecodeString(req.Sample)
			if err != nil {
				t.Errorf("decode sample base64: %v", err)
			}
			// Flip the 16-byte aligned prefix to simulate decryption.
			aligned := len(raw) &^ 15
			for i := 0; i < aligned; i++ {
				raw[i] ^= 0x5a
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"adamId":         req.AdamID,
					"keyUri":         req.URI,
					"decryptedBytes": aligned,
					"sample":         base64.StdEncoding.EncodeToString(raw),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx := context.Background()
	if !client.UsesDecryptSample(ctx) {
		t.Fatal("expected UsesDecryptSample to be true when capabilities.key=false and decryptSample=true")
	}

	// Short sample (<16 bytes) passes through without hitting the network.
	short := []byte{1, 2, 3, 4, 5}
	gotShort, err := client.DecryptSample(ctx, "123", PrefetchKeyURI, short)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotShort, short) {
		t.Fatalf("short sample mutated: got %x, want %x", gotShort, short)
	}
	if decryptCalls.Load() != 0 {
		t.Fatalf("short sample should not call /decrypt-sample, got %d calls", decryptCalls.Load())
	}

	// DecryptFragment routes to /decrypt-sample and never calls /key.
	sess, err := client.NewDecryptSession(ctx, "999999")
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sample := bytes.Repeat([]byte{0x11}, 20)
	want := append(bytes.Repeat([]byte{0x11 ^ 0x5a}, 16), bytes.Repeat([]byte{0x11}, 4)...)
	out, err := sess.DecryptFragment(PrefetchKeyURI, [][]byte{sample})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out[0], want) {
		t.Fatalf("decrypted sample = %x, want %x", out[0], want)
	}
	if keyCalls.Load() != 0 || decryptCalls.Load() != 1 {
		t.Fatalf("calls: key=%d decrypt=%d, want 0 and 1", keyCalls.Load(), decryptCalls.Load())
	}
}
