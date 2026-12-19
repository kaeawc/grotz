// Command proxy stands between the internet and Buildfarm, which has no way to check who is
// connecting. Every call needs the key in the x-grotz-key header.
//
//	proxy listen COMMAND...   open the public port, then run COMMAND cut off from the network
//	proxy serve               check keys and forward calls; exits with 0 when nobody is building
//	proxy history             send records of calls from standard input to DATABASE_URL (history.go)
//	proxy wake                wake the executors named on standard input (scale.go)
//	proxy awake               on an executor: answer wake requests, exit 0 when idle (scale.go)
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tinkworks/grotz/netns"
)

const (
	keyHeader = "x-grotz-key"
	// A machine that woke up and got no call with the key was woken by a scanner: sleep again soon.
	wakeGrace = 2 * time.Minute
	// Prometheus ports inside the network namespace (buildfarm.yml and start.sh).
	serverMetrics = "127.0.0.1:9091"
	workerMetrics = "127.0.0.1:9090"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("proxy: ")
	var err error
	switch {
	case len(os.Args) > 2 && os.Args[1] == "listen":
		err = listen(os.Args[2:])
	case len(os.Args) == 2 && os.Args[1] == "serve":
		err = serve()
	case len(os.Args) == 2 && os.Args[1] == "history":
		err = history()
	case len(os.Args) == 2 && os.Args[1] == "wake":
		err = wake()
	case len(os.Args) == 2 && os.Args[1] == "awake":
		err = awake()
	case len(os.Args) == 4 && os.Args[1] == "forward":
		err = forward(os.Args[2], os.Args[3])
	default:
		err = errors.New("usage: proxy listen COMMAND... | proxy serve | proxy history | proxy wake | proxy awake | proxy forward LISTEN TARGET")
	}
	if err != nil {
		log.Fatal(err)
	}
}

// readKey fails rather than let anything run open.
func readKey() ([32]byte, error) {
	key := os.Getenv("GROTZ_KEY")
	if len(key) < 32 || strings.TrimSpace(key) != key {
		return [32]byte{}, errors.New("GROTZ_KEY must be set, to at least 32 characters with no spaces around them")
	}
	return sha256.Sum256([]byte(key)), nil
}

// listen opens the port, then moves into a new network namespace that has only a loopback device
// and runs the command there. So nothing else can be reached from outside the machine, whatever
// address it listens on (Buildfarm's worker has no setting for that). The open port keeps working,
// because a socket belongs to the namespace it was made in. Callers queue on it until `serve`
// takes over, so the first call after a wake-up waits instead of failing.
func listen(command []string) error {
	if _, err := readKey(); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", ":8080")
	if err != nil {
		return err
	}
	file, err := listener.(*net.TCPListener).File()
	if err != nil {
		return err
	}
	// Before the port loses close-on-exec below, so that the history doesn't get it too.
	environment := os.Environ()
	var pipes []*os.File
	if os.Getenv("DATABASE_URL") != "" {
		environment = startHistory(environment, &pipes)
	}
	if names := os.Getenv(executorsEnv); len(executorNames(names)) > 0 {
		environment = startWake(environment, names, &pipes)
	}
	// Only now that both children run, so that neither holds the other's pipe.
	for _, pipe := range pipes {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, pipe.Fd(), syscall.F_SETFD, 0); errno != 0 {
			return os.NewSyscallError("fcntl", errno)
		}
	}
	fd := file.Fd()
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0); errno != 0 {
		return os.NewSyscallError("fcntl", errno) // it must survive the exec below
	}
	// The private listeners, if any, are made here too: the machine's private address is only
	// visible before the namespace change (private.go).
	var private []privateListener
	if ports := os.Getenv("PRIVATE_PORTS"); ports != "" {
		var err error
		if private, err = openPrivate(strings.Split(ports, ",")); err != nil {
			return err
		}
	}
	// Only this thread changes namespace, and it is the one that becomes the command.
	runtime.LockOSThread()
	if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
		return os.NewSyscallError("unshare", err)
	}
	if err := netns.LoopbackUp(); err != nil {
		return err
	}
	environment = append(environment, "LISTENER_FD="+strconv.Itoa(int(fd)))
	if len(private) > 0 {
		var fds []string
		for _, listener := range private {
			fds = append(fds, listener.port+"="+strconv.Itoa(int(listener.file.Fd())))
		}
		environment = append(environment,
			privateFdsEnv+"="+strings.Join(fds, ","),
			privateAllowEnv+"="+os.Getenv(privateAllowEnv))
	}
	return os.NewSyscallError("exec", syscall.Exec(command[0], command, environment))
}

// startHistory starts `proxy history` here, where Neon can be reached, as its own user and with nothing of
// this environment but the database's address. It returns the command's environment: without that
// address, and with the pipe's other end as HISTORY_FD and the child as HISTORY_PID, which it adds to pipes. If it can't
// start, there is no history, and builds go on.
func startHistory(environment []string, pipes *[]*os.File) []string {
	var kept, child []string
	for _, v := range environment {
		name, _, _ := strings.Cut(v, "=")
		switch name {
		case "DATABASE_URL":
			child = append(child, v)
			continue
		case "PATH", "SSL_CERT_FILE", "SSL_CERT_DIR":
			child = append(child, v)
		}
		kept = append(kept, v)
	}
	self, err := os.Executable()
	if err != nil {
		log.Printf("history: %v", err)
		return kept
	}
	read, write, err := os.Pipe()
	if err != nil {
		log.Printf("history: %v", err)
		return kept
	}
	defer read.Close()
	cmd := exec.Command(self, "history")
	cmd.Env = child
	cmd.Stdin = read
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 2005, Gid: 2005, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		log.Printf("history: %v", err)
		write.Close()
		return kept
	}
	// Still close-on-exec, so that a child started after this one doesn't hold it: listen clears
	// that last (inherit).
	*pipes = append(*pipes, write)
	return append(kept, "HISTORY_FD="+strconv.Itoa(int(write.Fd())), "HISTORY_PID="+strconv.Itoa(cmd.Process.Pid))
}

func serve() error {
	want, err := readKey()
	if err != nil {
		return err
	}
	minutes, err := strconv.Atoi(os.Getenv("IDLE_MINUTES"))
	if err != nil || minutes < 0 {
		return errors.New("IDLE_MINUTES must be a number (0: never sleep)")
	}
	idle := time.Duration(minutes) * time.Minute
	fd, err := strconv.Atoi(os.Getenv("LISTENER_FD"))
	if err != nil {
		return errors.New("LISTENER_FD is missing: start this through `proxy listen`")
	}
	listener, err := net.FileListener(os.NewFile(uintptr(fd), "listener"))
	if err != nil {
		return err
	}
	// Without HISTORY_FD (no DATABASE_URL), calls go straight through, unrecorded.
	var rec *recorder
	if v := os.Getenv("HISTORY_FD"); v != "" {
		if hfd, err := strconv.Atoi(v); err == nil {
			rec = newRecorder(os.NewFile(uintptr(hfd), "history"))
			defer rec.close()
			// start.sh ends this with TERM before the history: write out what is waiting first.
			terminated := make(chan os.Signal, 1)
			signal.Notify(terminated, syscall.SIGTERM)
			go func() {
				<-terminated
				rec.close()
				os.Exit(0)
			}()
		}
	}

	// Executors to wake when actions queue (scale.go), with each repository's gaps between builds
	// (idle.go).
	seen := newBuilds()
	if v := os.Getenv(wakeFdEnv); v != "" {
		if wfd, err := strconv.Atoi(v); err == nil {
			go scale(context.Background(), len(executorNames(os.Getenv(executorsEnv))), seen, os.NewFile(uintptr(wfd), "wake"))
		}
	}

	// The private link's listeners, made before the namespace change (private.go).
	networks := parseAllow(os.Getenv(privateAllowEnv))
	for _, spec := range strings.Split(os.Getenv(privateFdsEnv), ",") {
		if spec == "" {
			continue
		}
		port, fd, ok := strings.Cut(spec, "=")
		number, err := strconv.Atoi(fd)
		if !ok || err != nil {
			return errors.New("PRIVATE_FDS is malformed")
		}
		listener, err := net.FileListener(os.NewFile(uintptr(number), "private-"+port))
		if err != nil {
			return err
		}
		go servePrivate(listener, port, networks)
	}

	cleartextHTTP2 := new(http.Protocols)
	cleartextHTTP2.SetUnencryptedHTTP2(true)
	forward := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "127.0.0.1:8980"})
			r.Out.Header.Del(keyHeader)
		},
		Transport: &http.Transport{Protocols: cleartextHTTP2, DisableCompression: true},
		// No FlushInterval. Streams are flushed at once without it, and with it an error's headers
		// are sometimes flushed before its end, which Bazel reports as "unexpected EOS".
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				log.Printf("buildfarm: %v", err)
			}
			refuse(w, r, "14", "buildfarm did not answer", http.StatusBadGateway)
		},
	}

	var active, lastUsed atomic.Int64
	lastUsed.Store(time.Now().Add(min(wakeGrace, idle) - idle).UnixNano())
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return // 200 and nothing else
		}
		if !keyOK(want, r) {
			// Don't wait for a body that never ends.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			refuse(w, r, "16", "missing or wrong "+keyHeader, http.StatusUnauthorized)
			return
		}
		active.Add(1)
		defer func() {
			lastUsed.Store(time.Now().UnixNano())
			active.Add(-1)
		}()
		if strings.HasSuffix(r.URL.Path, executePathSuffix) {
			repo := repoOf(cleanClient(lastValue(r.Header, clientHeader)))
			id := decodeMetadata(r.Header.Get(metadataHeader)).Invocation
			seen.start(repo, id, time.Now())
			defer func() { seen.end(repo, id, time.Now()) }()
		}
		switch r.URL.Path {
		case "/metrics":
			forwardMetrics(w, r, serverMetrics)
			return
		case "/metrics/worker":
			forwardMetrics(w, r, workerMetrics)
			return
		}
		if rec != nil {
			rec.serve(forward, w, r)
			return
		}
		forward.ServeHTTP(w, r)
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true) // Fly's health check
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Handler:           http.HandlerFunc(handler),
		Protocols:         protocols,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: 1000},
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No read or write timeout: a call lasts as long as its compile or upload.
	}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for range time.Tick(time.Second) {
			quiet := time.Since(time.Unix(0, lastUsed.Load()))
			if idle > 0 && active.Load() == 0 && quiet > idle {
				log.Print("no calls, going to sleep")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = server.Shutdown(ctx) // the process ends either way
				return
			}
		}
	}()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped
	return nil
}

// forwardMetrics returns the Prometheus text from a loopback metrics server in the namespace. The key
// is checked before this is called. A scrape that finds the key can also wake the machine.
func forwardMetrics(w http.ResponseWriter, r *http.Request, addr string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		http.Error(w, "metrics not available", http.StatusBadGateway)
		return
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		log.Printf("metrics %s: %v", addr, err)
		http.Error(w, "metrics not available", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(response.Body, 8<<20))
}

// keyOK checks the key and nothing else: no other header, x-grotz-client included, has a say.
func keyOK(want [32]byte, r *http.Request) bool {
	// Hashing first makes both sides the same length, so the time taken says nothing.
	got := sha256.Sum256([]byte(r.Header.Get(keyHeader)))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// refuse answers a gRPC call with a gRPC status, so that clients show the message.
func refuse(w http.ResponseWriter, r *http.Request, code, message string, httpStatus int) {
	if !strings.HasPrefix(r.Header.Get("content-type"), "application/grpc") {
		w.WriteHeader(httpStatus)
		return
	}
	w.Header().Set("content-type", "application/grpc")
	w.Header().Set("grpc-status", code)
	w.Header().Set("grpc-message", message)
}
