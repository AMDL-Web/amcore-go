// Command amhelper runs the unified Apple Music local playback proxy over
// stdin/stdout JSON handshaking for out-of-process callers such as
// mygo-music-apple-music.
//
// Startup protocol:
//   - Caller writes one JSON line to stdin:
//     {"wrapper":"...","token":"...","cache":"...","covers":"...","uploads":"..."}
//   - amhelper writes one JSON line to stdout:
//     {"port":12345,"secret":"<32-hex>"}
//   - amhelper serves until stdin closes or SIGINT/SIGTERM is received, then
//     shuts down cleanly.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/AMDL-Web/amcore-go/amhelper"
)

func main() {
	log.SetFlags(log.Ltime)
	log.SetPrefix("amhelper ")

	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		log.Fatal("no config on stdin")
	}
	var cfg amhelper.Config
	if err := json.Unmarshal(line, &cfg); err != nil {
		log.Fatalf("config: %v", err)
	}
	if cfg.Apple == "" {
		cfg.Apple = os.Getenv("AMHELPER_APPLE")
	}

	srv, err := amhelper.Start(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	hello, err := json.Marshal(map[string]any{
		"port":   srv.Port(),
		"secret": srv.Secret(),
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s\n", hello)

	stdinClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, in)
		close(stdinClosed)
	}()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	select {
	case <-stdinClosed:
	case <-sigs:
	}
}
