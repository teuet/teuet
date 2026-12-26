// Serve the trial's locally built replacement and checksum on a free loopback port.
package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
)

func main() {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[2], []byte("http://"+listener.Addr().String()), 0o600); err != nil {
		log.Fatal(err)
	}
	fmt.Fprintln(os.Stderr, "serving trial release on", listener.Addr())
	log.Fatal(http.Serve(listener, http.FileServer(http.Dir(os.Args[1]))))
}
