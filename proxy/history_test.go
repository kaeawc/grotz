package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// field encodes one length-delimited field of a protocol buffer.
func field(number int, value []byte) []byte {
	out := []byte{byte(number<<3 | 2)}
	for n := len(value); ; n >>= 7 {
		if n < 0x80 {
			out = append(out, byte(n))
			break
		}
		out = append(out, byte(n)|0x80)
	}
	return append(out, value...)
}

func metadata(fields ...[]byte) string {
	var data []byte
	for _, f := range fields {
		data = append(data, f...)
	}
	return base64.StdEncoding.EncodeToString(data)
}

func TestDecodeMetadataWhole(t *testing.T) {
	tool := append(field(1, []byte("bazel")), field(2, []byte("8.4.2"))...)
	long := strings.Repeat("t", 300) // a length of two bytes
	header := metadata(
		field(1, tool),
		[]byte{0x40, 0x96, 0x01}, // field 8 as a varint: skipped
		field(2, []byte("abc123")),
		field(3, []byte("inv")),
		field(4, []byte("corr")),
		field(5, []byte("CppCompile")),
		field(6, []byte("//pkg:"+long)),
		field(7, []byte("k8-fastbuild")),
	)
	want := requestMetadata{"bazel", "8.4.2", "abc123", "inv", "corr", "CppCompile", "//pkg:" + long, "k8-fastbuild"}
	if got := decodeMetadata(header); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	// Without padding, as some clients send it.
	if got := decodeMetadata(strings.TrimRight(header, "=")); got != want {
		t.Errorf("unpadded: got %+v", got)
	}
}

func TestDecodeMetadataPartial(t *testing.T) {
	got := decodeMetadata(metadata(field(3, []byte("inv")), field(5, []byte("Javac"))))
	want := requestMetadata{Invocation: "inv", Mnemonic: "Javac"}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	line, _ := json.Marshal(record{requestMetadata: got})
	for _, column := range []string{"tool", "action_id", "target", "status"} {
		if strings.Contains(string(line), `"`+column+`"`) {
			t.Errorf("%s should be missing (null): %s", column, line)
		}
	}
}

func TestDecodeMetadataGarbage(t *testing.T) {
	for _, header := range []string{
		"",
		"not base64!",
		base64.StdEncoding.EncodeToString([]byte{0x1a, 0x10, 'x'}), // longer than what is there
		base64.StdEncoding.EncodeToString([]byte{0x1a}),            // no length
		base64.StdEncoding.EncodeToString([]byte{0x1b, 0x00}),      // wire type 3
		base64.StdEncoding.EncodeToString(append(field(3, []byte("inv")), 0xff)),
		base64.StdEncoding.EncodeToString(field(1, []byte{0x0a, 0x05, 'a'})), // broken tool_details
	} {
		if got := decodeMetadata(header); got != (requestMetadata{}) {
			t.Errorf("%q: got %+v, want nothing", header, got)
		}
	}
}

func TestCleanDropsNulAndLimitsLength(t *testing.T) {
	if got := clean("a\x00b"); got != "ab" {
		t.Errorf("got %q", got)
	}
	if got := clean(strings.Repeat("é", 1000)); len(got) > 1024 || !strings.HasPrefix(got, "é") || strings.ContainsRune(got, '�') {
		t.Errorf("got %d bytes", len(got))
	}
}

func TestRecordLine(t *testing.T) {
	status := 5
	call := record{
		At:              time.Date(2026, 12, 13, 10, 0, 0, 123000000, time.UTC),
		Method:          "/build.bazel.remote.execution.v2.ActionCache/GetActionResult",
		Status:          &status,
		Millis:          12,
		BytesIn:         100,
		BytesOut:        0,
		requestMetadata: requestMetadata{Invocation: "inv", Mnemonic: "CppCompile"},
	}
	line, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"at":"2026-12-13T10:00:00.123Z","method":"/build.bazel.remote.execution.v2.ActionCache/GetActionResult",` +
		`"status":5,"millis":12,"bytes_in":100,"bytes_out":0,"invocation":"inv","mnemonic":"CppCompile"}`
	if string(line) != want {
		t.Errorf("got  %s\nwant %s", line, want)
	}
	if line, _ := json.Marshal(record{}); strings.Contains(string(line), "status") {
		t.Errorf("no status must be null: %s", line)
	}
}

func TestCleanClient(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"  tinkworks/grotz/lane \t", "tinkworks/grotz/lane"},
		{"a\x00b\r\nc\x7fd\x1b[31me", "abc" + "d[31me"},
		{"caf\u00e9/\U0001F600/ci", "caf//ci"},
		{strings.Repeat("x", 500), strings.Repeat("x", maxClient)},
		{strings.Repeat("é", 500), ""},
		{strings.Repeat("x", maxClient-1) + " yyy", strings.Repeat("x", maxClient-1)},
	} {
		if got := cleanClient(c.in); got != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClientColumn(t *testing.T) {
	line, _ := json.Marshal(record{Client: "o/r/laptop"})
	if !strings.Contains(string(line), `"client":"o/r/laptop"`) {
		t.Errorf("client is missing: %s", line)
	}
	line, _ = json.Marshal(record{})
	if strings.Contains(string(line), "client") {
		t.Errorf("no client must be null: %s", line)
	}
}

// The key check looks at the key header only.
func TestKeyIgnoresClient(t *testing.T) {
	want := sha256.Sum256([]byte(strings.Repeat("k", 32)))
	for _, c := range []struct {
		key, client string
		ok          bool
	}{
		{strings.Repeat("k", 32), "", true},
		{strings.Repeat("k", 32), "anyone/anything/ci", true},
		{strings.Repeat("k", 32), strings.Repeat("\x00", 1000), true},
		{"", "", false},
		{"", "tinkworks/grotz/lane", false},
		{strings.Repeat("x", 32), strings.Repeat("k", 32), false},
	} {
		r := httptest.NewRequest("POST", "/a.B/C", nil)
		if c.key != "" {
			r.Header.Set(keyHeader, c.key)
		}
		r.Header[http.CanonicalHeaderKey(clientHeader)] = []string{c.client}
		if got := keyOK(want, r); got != c.ok {
			t.Errorf("key %q, client %q: got %v", c.key, c.client, got)
		}
	}
}

func TestGrpcStatus(t *testing.T) {
	for _, c := range []struct {
		header http.Header
		want   string
	}{
		{http.Header{"Grpc-Status": {"0"}}, "0"},
		{http.Header{http.TrailerPrefix + "Grpc-Status": {"5"}}, "5"},
		{http.Header{"Grpc-Status": {"x"}}, "nil"},
		{http.Header{}, "nil"},
	} {
		got := "nil"
		if s := grpcStatus(c.header); s != nil {
			got = fmt.Sprint(*s)
		}
		if got != c.want {
			t.Errorf("%v: got %s, want %s", c.header, got, c.want)
		}
	}
}

// Through httputil.ReverseProxy, as in serve: the body, the trailers and the status all arrive.
func TestRecorderThroughReverseProxy(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/trailers-only" {
			w.Header().Set("grpc-status", "16")
			return
		}
		w.Header().Set("Trailer", "Grpc-Status")
		_, _ = w.Write([]byte("hello"))
		http.NewResponseController(w).Flush()
		_, _ = w.Write([]byte(" world"))
		w.Header().Set("Grpc-Status", "5")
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

	lines := make(chan record, 10)
	go func() {
		decoder := json.NewDecoder(read)
		for {
			var call record
			if decoder.Decode(&call) != nil {
				close(lines)
				return
			}
			lines <- call
		}
	}()

	request, _ := http.NewRequest("POST", front.URL+"/a.B/C", strings.NewReader("1234567"))
	request.Header.Set(metadataHeader, metadata(field(3, []byte("inv"))))
	request.Header.Set(clientHeader, " acme/app/ci ")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != "hello world" || response.Trailer.Get("Grpc-Status") != "5" {
		t.Fatalf("body %q, trailers %v", body, response.Trailer)
	}
	call := <-lines
	if call.Method != "/a.B/C" || call.Status == nil || *call.Status != 5 || call.BytesIn != 7 ||
		call.BytesOut != 11 || call.Invocation != "inv" || call.Client != "acme/app/ci" {
		t.Errorf("got %+v", call)
	}

	response, err = http.Post(front.URL+"/trailers-only", "application/grpc", nil)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.Header.Get("Grpc-Status") != "16" {
		t.Fatalf("headers %v", response.Header)
	}
	call = <-lines
	if call.Status == nil || *call.Status != 16 || call.BytesIn != 0 || call.Invocation != "" || call.Client != "" {
		t.Errorf("trailers-only: got %+v", call)
	}

	rec.close()
	if _, ok := <-lines; ok {
		t.Error("more lines than calls")
	}
}

func TestRecorderDropsWhenFull(t *testing.T) {
	rec := &recorder{records: make(chan record, 1)}
	rec.add(record{})
	rec.add(record{})
	if rec.dropped.Load() != 1 {
		t.Errorf("dropped %d", rec.dropped.Load())
	}
}

// fakeNeon answers like Neon's /sql and keeps what it was sent.
type fakeNeon struct {
	mu       sync.Mutex
	inserts  [][]map[string]any
	queries  int
	failures int // answer this many queries with an error first
	headers  []string
}

func (f *fakeNeon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
	f.headers = append(f.headers, r.Header.Get("Neon-Connection-String"))
	if r.URL.Path != "/sql" || r.Method != "POST" {
		http.NotFound(w, r)
		return
	}
	if f.failures > 0 {
		f.failures--
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"password authentication failed for postgresql://u:s3cret@host/db","code":"28P01"}`))
		return
	}
	var body struct {
		Query  string `json:"query"`
		Params []any  `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Params == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if strings.HasPrefix(body.Query, "insert") {
		var rows []map[string]any
		if err := json.Unmarshal([]byte(body.Params[0].(string)), &rows); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.inserts = append(f.inserts, rows)
	}
	_, _ = w.Write([]byte(`{"command":"INSERT","rowCount":1,"rows":[],"fields":[]}`))
}

func testBatcher(t *testing.T, f *fakeNeon) (*batcher, *strings.Builder) {
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	db, err := newNeon("postgresql://u:s3cret@ep-x.example.neon.tech/db?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	db.endpoint = server.URL + "/sql"
	logs := new(strings.Builder)
	var mu sync.Mutex
	return &batcher{
		db:       db,
		size:     3,
		interval: time.Hour,
		backoff:  []time.Duration{time.Millisecond, time.Millisecond},
		logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			fmt.Fprintf(logs, format+"\n", args...)
		},
	}, logs
}

func lines(n int) string {
	var s strings.Builder
	for i := range n {
		fmt.Fprintf(&s, `{"at":"2026-12-13T10:00:00Z","method":"/m","millis":%d,"bytes_in":0,"bytes_out":0}`+"\n", i)
	}
	return s.String()
}

// A table made before the column existed gets it before the first insert, which names it.
func TestBatcherAddsClientColumnBeforeInserting(t *testing.T) {
	var queries []string
	b := &batcher{db: queryFunc(func(q string) error { queries = append(queries, q); return nil }),
		size: 1, interval: time.Hour, logf: t.Fatalf}
	b.run(strings.NewReader(`{"at":"2026-12-13T10:00:00Z","method":"/m","millis":1,"bytes_in":0,"bytes_out":0,"client":"o/r/ci"}` + "\n"))
	alter, insert := -1, -1
	for i, q := range queries {
		if strings.Contains(q, "add column if not exists client text") {
			alter = i
		}
		if strings.HasPrefix(q, "insert") && insert < 0 {
			insert = i
		}
	}
	if alter < 0 || insert < 0 || alter > insert || !strings.Contains(queries[insert], "configuration, client, queue_ms)") {
		t.Errorf("queries: %q", queries)
	}
}

type queryFunc func(q string) error

func (f queryFunc) query(q string, _ ...any) error { return f(q) }

func TestNeonEndpoint(t *testing.T) {
	db, err := newNeon("postgresql://u:p@ep-cool-name-123456.us-east-2.aws.neon.tech/neondb?sslmode=require")
	if err != nil || db.endpoint != "https://ep-cool-name-123456.us-east-2.aws.neon.tech/sql" {
		t.Errorf("got %v, %v", db, err)
	}
	if _, err := newNeon("::not a url s3cret"); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("got %v", err)
	}
}

func TestBatcherSizesAndEnd(t *testing.T) {
	f := &fakeNeon{}
	b, logs := testBatcher(t, f)
	b.run(strings.NewReader(lines(7) + "not json\n"))
	if len(f.inserts) != 3 || len(f.inserts[0]) != 3 || len(f.inserts[1]) != 3 || len(f.inserts[2]) != 1 {
		t.Fatalf("batches %v", f.inserts)
	}
	if f.inserts[2][0]["millis"] != 6.0 {
		t.Errorf("last row %v", f.inserts[2][0])
	}
	// The table, its two added columns and its two indexes once, then the three inserts.
	if f.queries != 8 {
		t.Errorf("%d queries", f.queries)
	}
	for _, h := range f.headers {
		if h != "postgresql://u:s3cret@ep-x.example.neon.tech/db?sslmode=require" {
			t.Errorf("Neon-Connection-String %q", h)
		}
	}
	if logs.Len() != 0 {
		t.Errorf("logs: %s", logs)
	}
}

func TestBatcherSendsOnTime(t *testing.T) {
	f := &fakeNeon{}
	b, _ := testBatcher(t, f)
	b.interval = 20 * time.Millisecond
	read, write := io.Pipe()
	done := make(chan struct{})
	go func() { b.run(read); close(done) }()
	_, _ = io.WriteString(write, lines(1))
	time.Sleep(200 * time.Millisecond)
	f.mu.Lock()
	sent := len(f.inserts)
	f.mu.Unlock()
	if sent != 1 {
		t.Errorf("%d batches before the end", sent)
	}
	write.Close()
	<-done
}

func TestBatcherRetriesThenDrops(t *testing.T) {
	f := &fakeNeon{failures: 2}
	b, logs := testBatcher(t, f)
	b.run(strings.NewReader(lines(2)))
	if len(f.inserts) != 1 || len(f.inserts[0]) != 2 {
		t.Errorf("after two failures: %v", f.inserts)
	}
	if logs.Len() != 0 {
		t.Errorf("logs: %s", logs)
	}

	f = &fakeNeon{failures: 100}
	b, logs = testBatcher(t, f)
	b.run(strings.NewReader(lines(2)))
	if len(f.inserts) != 0 || f.queries != 3 {
		t.Errorf("%d queries, %v", f.queries, f.inserts)
	}
	got := logs.String()
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, "dropped 2 calls") {
		t.Errorf("logs: %q", got)
	}
	if strings.Contains(got, "s3cret") {
		t.Errorf("the address is in the log: %q", got)
	}
}

func TestNeonUnreachableIsNotLoggedWithAddress(t *testing.T) {
	db, _ := newNeon("postgresql://u:s3cret@127.0.0.1:1/db")
	db.endpoint = "http://127.0.0.1:1/sql"
	err := db.query("select 1")
	if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "/sql") {
		t.Errorf("got %v", err)
	}
}

func TestClientTakesLastValue(t *testing.T) {
	h := http.Header{}
	if got := lastValue(h, clientHeader); got != "" {
		t.Fatalf("no header: got %q", got)
	}
	h.Add(clientHeader, "o/r/laptop")
	h.Add(clientHeader, "o/r/ci")
	if got := lastValue(h, clientHeader); got != "o/r/ci" {
		t.Fatalf("got %q, want the command line's o/r/ci", got)
	}
}
