package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestScalerWakesAfterTheQueueWaits(t *testing.T) {
	s := newScaler(2)
	start := time.Unix(1000, 0)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	steps := []struct {
		second, queued int
		want           []int
	}{
		{0, 0, nil},
		{2, 5, nil},       // queued from here
		{10, 5, nil},      // 8 s
		{12, 5, []int{0}}, // 10 s: the first
		{14, 5, nil},      // asked already
		{42, 5, []int{1}}, // 40 s: the second
		{60, 5, nil},
		{72, 5, []int{0}},     // a minute since the first was asked
		{74, 9, nil},          // never a third: there are two
		{76, 0, nil},          // the queue is empty
		{78, 3, nil},          // queued again, from here
		{88, 3, nil},          // 10 s, but the first was asked 16 s ago
		{132, 3, []int{0, 1}}, // 54 s: both, each asked over a minute ago
	}
	for _, step := range steps {
		if got := s.step(at(step.second), step.queued); !slices.Equal(got, step.want) {
			t.Fatalf("at %d s with %d queued: woke %v, want %v", step.second, step.queued, got, step.want)
		}
	}
}

func TestScalerWithoutExecutorsWakesNone(t *testing.T) {
	s := newScaler(0)
	now := time.Unix(0, 0)
	for i := range 100 {
		if got := s.step(now.Add(time.Duration(i)*time.Second), 50); got != nil {
			t.Fatalf("woke %v", got)
		}
	}
}

const serverText = `# HELP queue_size Queue size.
# TYPE queue_size gauge
queue_size{queue_name="cpu",} 7.0
queue_size{queue_name="other",} 3.0
queue_size_total 99.0
`

func TestGauge(t *testing.T) {
	if v, ok := gauge(serverText, "queue_size", `queue_name="cpu"`); !ok || v != 7 {
		t.Fatalf("cpu queue: %v %v", v, ok)
	}
	if v, ok := gauge(serverText, "queue_size"); !ok || v != 10 {
		t.Fatalf("all queues: %v %v", v, ok)
	}
	if _, ok := gauge(serverText, "pre_queue_size"); ok {
		t.Fatal("found a metric that isn't there")
	}
	if v, ok := gauge("execution_slot_usage 2.0\n", "execution_slot_usage"); !ok || v != 2 {
		t.Fatalf("without labels: %v %v", v, ok)
	}
}

func TestBusy(t *testing.T) {
	cases := []struct {
		text string
		err  error
		want bool
	}{
		{"execution_slot_usage 0.0\ninput_fetch_slot_usage 0.0\n", nil, false},
		{"execution_slot_usage 1.0\ninput_fetch_slot_usage 0.0\n", nil, true},
		{"execution_slot_usage 0.0\ninput_fetch_slot_usage 3.0\n", nil, true},
		{"execution_slot_usage 0.0\ninput_fetch_slot_usage 0.0\nreport_result_slot_usage 1.0\n", nil, true},
		{"jvm_threads 40.0\n", nil, true}, // not the worker's metrics yet
		{"", errors.New("connection refused"), true},
	}
	for _, c := range cases {
		if got := busy(c.text, c.err); got != c.want {
			t.Errorf("busy(%q, %v) = %v", c.text, c.err, got)
		}
	}
}

func TestWakeOneSendsTheKey(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != wakePath || r.Header.Get(keyHeader) != key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	if err := wakeOne(server.Client(), server.URL+wakePath, key); err != nil {
		t.Fatal(err)
	}
	if err := wakeOne(server.Client(), server.URL+wakePath, "wrong"); err == nil {
		t.Fatal("a refused wake was taken for a wake")
	}
}

func TestExecutorNames(t *testing.T) {
	if got := executorNames(" a.flycast, ,b.flycast,"); !slices.Equal(got, []string{"a.flycast", "b.flycast"}) {
		t.Fatalf("%v", got)
	}
	if got := executorNames(""); got != nil {
		t.Fatalf("%v", got)
	}
}

func TestWakeIdleStaysWithinBounds(t *testing.T) {
	for seconds, want := range map[int]time.Duration{
		1:     idleMin,
		240:   4 * time.Minute,
		99999: idleMax,
	} {
		if got := wakeIdle(seconds); got != want {
			t.Errorf("wakeIdle(%d) = %v, want %v", seconds, got, want)
		}
	}
}
