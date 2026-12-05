// Command docreader is the document reader helper of the macOS app (Proposal DA-140). The
// helper host starts it under its own Seatbelt profile (cmd/desktop/helpers/sandbox/
// docreader.sb): no network but its one loopback port, no file writes, and no access to the
// app's data, Keychain or wallet. It runs internal/docread, LiteParse in WebAssembly, so the
// app itself never compiles WebAssembly and keeps the hardened runtime with no permission
// for executable memory.
//
//	docreader --port PORT --key-fd 3 3<KEY
//
// The session key arrives on file descriptor 3, 64 lowercase hex digits and a newline, and
// never in argv, the environment or a file. The helper prints its ready line on stdout once
// it listens. It exits 2 when it refuses its key or arguments and 3 when it cannot listen.
package main

import (
	"bufio"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"accesslayer/internal/docread"
	"accesslayer/internal/docread/remote"
)

// readyLine is what the helper host waits for (cmd/helperhost/docreader.go).
const readyLine = "accesslayer-docreader ready"

func main() {
	port := flag.Int("port", 0, "loopback port to listen on")
	keyFD := flag.Int("key-fd", 3, "file descriptor that holds the session key")
	flag.Parse()
	log.SetFlags(0)
	if *port < 1024 || *port > 65535 {
		log.Print("docreader: the port must be 1024 to 65535")
		os.Exit(2)
	}
	key, err := readKey(*keyFD)
	if err != nil {
		log.Printf("docreader: %v", err)
		os.Exit(2)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		log.Print("docreader: cannot listen on its port")
		os.Exit(3)
	}
	srv := &http.Server{
		Handler:           remote.NewServer(key, &docread.Reader{}, *port),
		ReadHeaderTimeout: 10 * time.Second,
		// A whole document may take docread.MaxTimeout to read.
		ReadTimeout:    time.Minute,
		WriteTimeout:   docread.MaxTimeout + time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 16 << 10,
		ErrorLog:       log.New(discard{}, "", 0),
	}
	fmt.Println(readyLine)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Print("docreader: stopped serving")
		os.Exit(1)
	}
}

// readKey reads the key from fd and closes it: 64 lowercase hex digits, then a newline or
// the end of the pipe.
func readKey(fd int) ([]byte, error) {
	f := os.NewFile(uintptr(fd), "key")
	if f == nil {
		return nil, errors.New("no key descriptor")
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(f, 128).ReadString('\n')
	if err != nil && line == "" {
		return nil, errors.New("cannot read the key")
	}
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}
	if len(line) != 64 {
		return nil, errors.New("the key must be 64 lowercase hex digits")
	}
	for _, c := range line {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return nil, errors.New("the key must be 64 lowercase hex digits")
		}
	}
	return hex.DecodeString(line)
}

// discard drops the server's error log, which can quote a request line.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
