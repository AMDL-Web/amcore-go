//go:build !darwin

package motionvideo

// Hardware reports whether OS hardware video decoding is available.
// Non-macOS targets decode via the embedded WebAssembly H.264 decoder.
func Hardware() bool { return false }

func openHardware([]byte) (Decoder, error) { return nil, ErrUnsupported }

func openHardwareFile(string) (Decoder, error) { return nil, ErrUnsupported }
