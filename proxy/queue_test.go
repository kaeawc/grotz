package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
)

func testVarintField(number int, value uint64) []byte {
	out := []byte{byte(number<<3 | 0)}
	for value >= 0x80 {
		out = append(out, byte(value)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}

func testTimestamp(seconds int64, nanos uint32) []byte {
	return append(testVarintField(1, uint64(seconds)), testVarintField(2, uint64(nanos))...)
}

func testGrpcFrame(message []byte) []byte {
	out := make([]byte, 5, 5+len(message))
	binary.BigEndian.PutUint32(out[1:], uint32(len(message)))
	return append(out, message...)
}

func testOperationResponse(queuedSeconds int64, queuedNanos uint32, startSeconds int64, startNanos uint32) []byte {
	metadata := append(field(2, testTimestamp(queuedSeconds, queuedNanos)), field(3, testTimestamp(startSeconds, startNanos))...)
	result := field(9, metadata)
	response := field(1, result)
	anyResponse := append(field(1, []byte("type.googleapis.com/build.bazel.remote.execution.v2.ExecuteResponse")), field(2, response)...)
	return field(5, anyResponse)
}

func TestQueueSnifferMillis(t *testing.T) {
	sniffer := newQueueSniffer("/build.bazel.remote.execution.v2.Execution/Execute")
	if sniffer == nil {
		t.Fatal("Execute path should be sniffed")
	}
	// An intermediate Operation without a response, then the final one, split mid-frame.
	first := testGrpcFrame(field(1, []byte("operations/abc")))
	second := testGrpcFrame(testOperationResponse(1000, 250_000_000, 1001, 750_000_000))
	data := append(first, second...)
	for i := 0; i < len(data); i += 3 {
		end := min(i+3, len(data))
		sniffer.Write(data[i:end])
	}
	if sniffer.queueMs == nil || *sniffer.queueMs != 1500 {
		t.Fatalf("queueMs = %v, want 1500", sniffer.queueMs)
	}
}

func TestQueueSnifferIgnoresOtherPathsAndMissingFields(t *testing.T) {
	if newQueueSniffer("/build.bazel.remote.execution.v2.ActionCache/GetActionResult") != nil {
		t.Error("non-Execute path should not be sniffed")
	}
	sniffer := newQueueSniffer("/Execution/Execute")
	sniffer.Write(testGrpcFrame(field(1, []byte("operations/abc"))))
	if sniffer.queueMs != nil {
		t.Errorf("queueMs = %v, want nil without a response", *sniffer.queueMs)
	}
}

func TestQueueSnifferStopsOnLargeOrCompressedFrame(t *testing.T) {
	for _, frame := range [][]byte{
		append([]byte{1, 0, 0, 0, 1}, 'x'),
		append([]byte{0, 0xff, 0xff, 0xff, 0x7f}, 'x'),
	} {
		sniffer := newQueueSniffer("/Execution/Execute")
		sniffer.Write(frame)
		if !sniffer.disabled || sniffer.queueMs != nil {
			t.Errorf("want disabled sniffer, got %+v", sniffer)
		}
	}
}

func TestQueueMillisRecorded(t *testing.T) {
	body := testGrpcFrame(testOperationResponse(1000, 0, 1002, 0))
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		_, _ = w.Write(body)
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	forward := httputil.NewSingleHostReverseProxy(target)
	read, write := io.Pipe()
	rec := newRecorder(write)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.serve(forward, w, r)
	}))
	defer front.Close()

	lines := make(chan record, 1)
	go func() {
		var call record
		if json.NewDecoder(read).Decode(&call) == nil {
			lines <- call
		}
	}()
	response, err := http.Post(front.URL+"/build.bazel.remote.execution.v2.Execution/Execute", "application/grpc", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	call := <-lines
	if call.QueueMillis == nil || *call.QueueMillis != 2000 {
		t.Errorf("queue_ms = %v, want 2000", call.QueueMillis)
	}
	rec.close()
}
