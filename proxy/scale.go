package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Executors that wake on demand (#29 workstream 4, #45). On the main machine, `proxy serve` reads
// Buildfarm's queue every few seconds and decides which executors should be awake. It can't reach
// them from its network namespace, so it writes their numbers to a pipe, and `proxy wake`, started
// by `proxy listen` outside the namespace, sends each a key-checked request on its private flycast
// address. Fly's proxy starts a stopped machine when a request arrives, so no Fly API token is on a
// machine that runs actions. On an executor, `proxy awake` answers those requests and ends when the
// worker has had nothing to do for a while, which stops the machine.
const (
	executorsEnv = "EXECUTORS" // comma-separated flycast names of the executor apps, in waking order
	wakeFdEnv    = "WAKE_FD"
	wakePidEnv   = "WAKE_PID"
	wakePort     = "8080"
	wakePath     = "/wake"
	// The scaler's pace: wake the first executor once actions have queued this long, one more for
	// each further step, and ask again an executor that should be awake this often.
	wakeAfter = 10 * time.Second
	wakeStep  = 30 * time.Second
	wakeAgain = time.Minute
	// How often the queue and an executor's worker are read.
	scalePoll = 2 * time.Second
	idlePoll  = 5 * time.Second
)

// scaler decides which executors to wake from how long actions have been queued. It has no clock
// of its own.
type scaler struct {
	executors   int
	queuedSince time.Time
	lastWake    []time.Time
	wakeAfter   time.Duration
	wakeStep    time.Duration
	wakeAgain   time.Duration
}

func newScaler(executors int) *scaler {
	return &scaler{
		executors: executors,
		lastWake:  make([]time.Time, executors),
		wakeAfter: wakeAfter,
		wakeStep:  wakeStep,
		wakeAgain: wakeAgain,
	}
}

// step takes the number of queued actions at now and returns the executors to wake.
func (s *scaler) step(now time.Time, queued int) []int {
	if queued <= 0 {
		s.queuedSince = time.Time{}
		return nil
	}
	if s.queuedSince.IsZero() {
		s.queuedSince = now
	}
	waited := now.Sub(s.queuedSince)
	if waited < s.wakeAfter {
		return nil
	}
	want := min(s.executors, 1+int((waited-s.wakeAfter)/s.wakeStep))
	var wake []int
	for i := range want {
		if s.lastWake[i].IsZero() || now.Sub(s.lastWake[i]) >= s.wakeAgain {
			s.lastWake[i] = now
			wake = append(wake, i)
		}
	}
	return wake
}

// gauge returns the sum of a Prometheus metric's samples whose labels contain every one of labels,
// and whether there was any.
func gauge(text, name string, labels ...string) (float64, bool) {
	var sum float64
	found := false
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, name)
		if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '{') {
			continue
		}
		matched := true
		for _, label := range labels {
			if !strings.Contains(rest, label) {
				matched = false
			}
		}
		if !matched {
			continue
		}
		fields := strings.Fields(rest[strings.LastIndexByte(rest, '}')+1:])
		if len(fields) == 0 {
			continue
		}
		value, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue
		}
		sum += value
		found = true
	}
	return sum, found
}

// scrape reads a loopback Prometheus endpoint.
func scrape(ctx context.Context, addr string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		return "", err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metrics %s: %s", addr, response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	return string(body), err
}

// scale runs in `proxy serve`: it reads the server's queue and writes the number of each executor to
// wake and the seconds it should wait idle (idle.go), one per line, to the pipe. It never affects calls.
func scale(ctx context.Context, executors int, seen *builds, pipe io.Writer) {
	s := newScaler(executors)
	ticker := time.NewTicker(scalePoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			text, err := scrape(ctx, serverMetrics)
			if err != nil {
				continue // nothing known is nothing to wake for
			}
			queued, _ := gauge(text, "queue_size", `queue_name="cpu"`)
			for _, i := range s.step(now, int(queued)) {
				idle := int(seen.idleFor(now) / time.Second)
				if _, err := fmt.Fprintf(pipe, "%d %d\n", i, idle); err != nil {
					// `proxy wake` has ended: no executor wakes until the machine starts again, and
					// builds go on here.
					log.Printf("wake: %v; executors won't wake until the next start", err)
					return
				}
			}
		}
	}
}

// startWake starts `proxy wake` outside the namespace, as nobody, with the key and the executors'
// names and nothing else. It returns the command's environment with the pipe's other end as WAKE_FD,
// which it adds to pipes.
// If it can't start, no executor wakes, and builds go on here.
func startWake(environment []string, names string, pipes *[]*os.File) []string {
	self, err := os.Executable()
	if err != nil {
		log.Printf("wake: %v", err)
		return environment
	}
	read, write, err := os.Pipe()
	if err != nil {
		log.Printf("wake: %v", err)
		return environment
	}
	defer read.Close()
	cmd := exec.Command(self, "wake")
	cmd.Env = []string{"GROTZ_KEY=" + os.Getenv("GROTZ_KEY"), executorsEnv + "=" + names, "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = read
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		log.Printf("wake: %v", err)
		write.Close()
		return environment
	}
	// Still close-on-exec: listen clears that once every child has started.
	*pipes = append(*pipes, write)
	return append(environment, wakeFdEnv+"="+strconv.Itoa(int(write.Fd())), wakePidEnv+"="+strconv.Itoa(cmd.Process.Pid))
}

// executorNames splits EXECUTORS.
func executorNames(value string) []string {
	var names []string
	for name := range strings.SplitSeq(value, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// wake reads lines of an executor's number and its idle seconds from standard input and asks each
// executor to start. A request that fails is logged; the scaler asks again while actions still queue.
func wake() error {
	key := os.Getenv("GROTZ_KEY")
	names := executorNames(os.Getenv(executorsEnv))
	if key == "" || len(names) == 0 {
		return fmt.Errorf("wake: GROTZ_KEY and %s must be set", executorsEnv)
	}
	client := &http.Client{Timeout: 60 * time.Second} // a stopped machine takes a few seconds
	lines := bufio.NewScanner(os.Stdin)
	for lines.Scan() {
		number, seconds, _ := strings.Cut(lines.Text(), " ")
		i, err := strconv.Atoi(number)
		if err != nil || i < 0 || i >= len(names) {
			continue
		}
		idle, err := strconv.Atoi(seconds)
		if err != nil || idle <= 0 {
			continue
		}
		go func(name string) {
			url := fmt.Sprintf("http://%s:%s%s?idle=%d", name, wakePort, wakePath, idle)
			if err := wakeOne(client, url, key); err != nil {
				log.Printf("wake %s: %v", name, err)
			}
		}(names[i])
	}
	return lines.Err()
}

func wakeOne(client *http.Client, url, key string) error {
	request, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	request.Header.Set(keyHeader, key)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("answered %s", response.Status)
	}
	return nil
}

// busy says whether an executor's worker has anything in hand, from its metrics: an action fetching
// inputs, running, or writing its outputs to the main machine. Metrics it can't
// read count as busy: the worker may still be listing its cache.
func busy(text string, err error) bool {
	if err != nil {
		return true
	}
	total := 0.0
	seen := false
	for _, name := range []string{"execution_slot_usage", "input_fetch_slot_usage", "report_result_slot_usage"} {
		if v, ok := gauge(text, name); ok {
			total += v
			seen = true
		}
	}
	return !seen || total > 0
}

// awake runs on an executor: it answers wake requests that have the key, and ends with 0 once the
// worker has been idle for a while, so that the machine stops. The while is EXECUTOR_IDLE_MINUTES
// until a wake request says otherwise with ?idle=SECONDS (idle.go), within idleMin and idleMax.
func awake() error {
	want, err := readKey()
	if err != nil {
		return err
	}
	minutes, err := strconv.Atoi(os.Getenv("EXECUTOR_IDLE_MINUTES"))
	if err != nil || minutes <= 0 {
		return fmt.Errorf("EXECUTOR_IDLE_MINUTES must be a number of minutes above 0")
	}
	var idle atomic.Int64
	idle.Store(int64(time.Duration(minutes) * time.Minute))
	server := &http.Server{
		Addr: ":" + wakePort,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				return
			}
			if r.URL.Path != wakePath || r.Method != http.MethodPost || !keyOK(want, r) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if seconds, err := strconv.Atoi(r.URL.Query().Get("idle")); err == nil {
				idle.Store(int64(wakeIdle(seconds)))
			}
			w.WriteHeader(http.StatusNoContent)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	last := time.Now()
	ticker := time.NewTicker(idlePoll)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case now := <-ticker.C:
			if busy(scrape(context.Background(), workerMetrics)) {
				last = now
			} else if wait := time.Duration(idle.Load()); now.Sub(last) >= wait {
				log.Printf("awake: the worker was idle for %v, stopping", wait)
				return server.Close()
			}
		}
	}
}

// wakeIdle is the wait a wake request asks for, kept within idleMin and idleMax.
func wakeIdle(seconds int) time.Duration {
	return min(max(time.Duration(seconds)*time.Second, idleMin), idleMax)
}
