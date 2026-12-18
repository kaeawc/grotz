package main

import (
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The private link: the proxy opens a few more listeners on the machine's private (Fly 6PN) address
// before it moves into its own network namespace, and forwards each accepted connection to the same
// port on loopback inside. The services (Buildfarm's server and worker, Valkey) keep listening on
// loopback only, so nothing outside the machine can reach them except through here, and only from the
// addresses in PRIVATE_ALLOW. Used by the executor trial (#29, #37).
const (
	privateFdsEnv   = "PRIVATE_FDS"   // "8980=7,8981=8,6379=9"
	privateAllowEnv = "PRIVATE_ALLOW" // comma-separated IPs or CIDRs; empty refuses every connection
	privateBindEnv  = "PRIVATE_BIND"  // an address to listen on; empty takes the machine's private IPv6
)

// privateListener is one listener made before the namespace change, kept as its file descriptor.
type privateListener struct {
	port string
	file *os.File
}

// openPrivate makes a listener for each port on the private address. It must run before the
// namespace change, where the machine's private address is still visible.
func openPrivate(ports []string) ([]privateListener, error) {
	var listeners []privateListener
	for _, port := range ports {
		if _, err := strconv.Atoi(port); err != nil {
			return nil, errors.New("PRIVATE_PORTS must be port numbers")
		}
		address := os.Getenv(privateBindEnv)
		if address == "" {
			var err error
			address, err = privateAddress()
			if err != nil {
				return nil, err
			}
		}
		listener, err := net.Listen("tcp", net.JoinHostPort(address, port))
		if err != nil {
			return nil, err
		}
		file, err := listener.(*net.TCPListener).File()
		listener.Close()
		if err != nil {
			return nil, err
		}
		fd := file.Fd()
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0); errno != 0 {
			return nil, os.NewSyscallError("fcntl", errno)
		}
		listeners = append(listeners, privateListener{port: port, file: file})
	}
	return listeners, nil
}

// privateAddress is the machine's Fly 6PN address: the first global unicast IPv6 address.
func privateAddress() (string, error) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.To4() != nil || !ip.IsGlobalUnicast() {
			continue
		}
		return ip.String(), nil
	}
	return "", errors.New("no private IPv6 address; set " + privateBindEnv)
}

// parseAllow reads PRIVATE_ALLOW into networks. A bare address is one host.
func parseAllow(value string) []*net.IPNet {
	var networks []*net.IPNet
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if !strings.Contains(item, "/") {
			if ip := net.ParseIP(item); ip != nil {
				bits := 128
				if ip.To4() != nil {
					ip, bits = ip.To4(), 32
				}
				networks = append(networks, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			}
			continue
		}
		if _, network, err := net.ParseCIDR(item); err == nil {
			networks = append(networks, network)
		}
	}
	return networks
}

func allowed(ip net.IP, networks []*net.IPNet) bool {
	for _, network := range networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// servePrivate accepts on a listener made by openPrivate and forwards each allowed connection to
// loopback:port, where the real service listens inside the namespace. It never returns.
func servePrivate(listener net.Listener, port string, networks []*net.IPNet) {
	for {
		connection, err := listener.Accept()
		if err != nil {
			log.Printf("private %s: %v", port, err)
			return
		}
		go forwardPrivate(connection, port, networks)
	}
}

func forwardPrivate(connection net.Conn, port string, networks []*net.IPNet) {
	defer connection.Close()
	peer := remoteIP(connection.RemoteAddr())
	if !allowed(peer, networks) {
		log.Printf("private %s: refused %s", port, peer)
		return
	}
	backend, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 5*time.Second)
	if err != nil {
		log.Printf("private %s: %v", port, err)
		return
	}
	defer backend.Close()
	pipe(connection, backend)
}

// pipe copies both ways until either side ends.
func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	<-done
}

func remoteIP(address net.Addr) net.IP {
	switch a := address.(type) {
	case *net.TCPAddr:
		return a.IP
	}
	host, _, err := net.SplitHostPort(address.String())
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}
