package main

import (
	"log"
	"net"
	"time"
)

// forward listens on one address and sends each connection to another. The executor role uses it
// (start-executor.sh): Buildfarm finds the main worker's CAS by the name that worker registered in
// Valkey, 127.0.0.1:8981, which is right inside the main machine's namespace and nowhere else. On
// the executor, that address forwards to the main machine's private link.
func forward(listen, target string) error {
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	return serveForward(listener, target)
}

func serveForward(listener net.Listener, target string) error {
	for {
		connection, err := listener.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer connection.Close()
			backend, err := net.DialTimeout("tcp", target, 5*time.Second)
			if err != nil {
				log.Printf("forward %s: %v", target, err)
				return
			}
			defer backend.Close()
			pipe(connection, backend)
		}()
	}
}
